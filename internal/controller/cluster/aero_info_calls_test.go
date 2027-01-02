/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	"github.com/aerospike/aerospike-management-lib/deployment"
)

// TestNewPodsHostConnWithOption verifies the classification logic inside
// newPodsHostConnWithOption that was changed as part of the sidecar-failure
// handling PR:
//
//   - A terminating pod is always skipped (IsPodTerminating guard).
//   - A sidecar-failed pod whose server container is running must be INCLUDED
//     in the returned host connections (server is reachable even with a broken sidecar).
//   - A server-failed pod that is in ignorablePodNames must be SKIPPED silently.
//   - A server-failed pod that is NOT ignorable must produce an error so the
//     reconcile loop retries rather than issuing incomplete cluster info calls.
func TestNewPodsHostConnWithOption(t *testing.T) {
	aeroCluster := newTestAerospikeCluster(namespace, clusterName)
	r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{})

	// terminatingPod must be built directly (not through the fake client) because
	// DeletionTimestamp is a server-managed field.
	now := metav1.Now()
	terminatingPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod-terminating",
			DeletionTimestamp: &now,
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{serverContainer(true)},
		},
	}

	sidecarFailedPod := *sidecarCrashPod("pod-sidecar-fail", namespace, clusterName, 0)
	serverFailedPod := *crashLoopServerPod("pod-server-fail", namespace, clusterName, 0)

	tests := []struct {
		ignorable sets.Set[string]
		name      string
		pods      []corev1.Pod
		wantConns int
		wantErr   bool
	}{
		{
			name:      "terminating pod is always skipped",
			pods:      []corev1.Pod{terminatingPod},
			ignorable: sets.New[string](),
			wantConns: 0,
		},
		{
			name:      "sidecar-failed pod with running server is included",
			pods:      []corev1.Pod{sidecarFailedPod},
			ignorable: sets.New[string](),
			wantConns: 1,
		},
		{
			name:      "server-failed pod in ignorablePodNames is silently skipped",
			pods:      []corev1.Pod{serverFailedPod},
			ignorable: sets.New(serverFailedPod.Name),
			wantConns: 0,
		},
		{
			name:      "server-failed pod not in ignorablePodNames returns an error",
			pods:      []corev1.Pod{serverFailedPod},
			ignorable: sets.New[string](),
			wantErr:   true,
		},
		{
			name:      "mixed list: sidecar-failed included, server-failed ignorable and terminating skipped",
			pods:      []corev1.Pod{terminatingPod, sidecarFailedPod, serverFailedPod},
			ignorable: sets.New(serverFailedPod.Name),
			wantConns: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conns, err := r.newPodsHostConnWithOption(tt.pods, tt.ignorable)

			if tt.wantErr {
				if err == nil {
					t.Error("expected an error, got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if len(conns) != tt.wantConns {
				t.Errorf("expected %d connections, got %d", tt.wantConns, len(conns))
			}
		})
	}
}

// TestWaitForMultipleNodesSafeStopReadyZeroesMFD checks when migrate-fill-delay is sent to the
// nodes although DynamicMigrateFillDelay already holds the wanted value. No server listens on the
// pod's port, so the first info call fails and its error tells which call it was.
func TestWaitForMultipleNodesSafeStopReadyZeroesMFD(t *testing.T) {
	const setMFDCmd = "migrate-fill-delay=0"

	tests := []struct {
		revisionChanged sets.Set[int]
		name            string
		drain           bool
		wantSent        bool
	}{
		{
			name:            "drain during a revision change sends it again",
			revisionChanged: sets.New(2),
			drain:           true,
			wantSent:        true,
		},
		{
			name:  "drain without a revision change is skipped",
			drain: true,
		},
		{
			name:            "no drain during a revision change is skipped",
			revisionChanged: sets.New(2),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The bubble's fake clock skips the sleep before the stability check.
			synctest.Test(t, func(t *testing.T) {
				aeroCluster := newTestAerospikeCluster(namespace, clusterName)
				network := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
				network[asdbv1.ConfKeyNetworkService].(map[string]interface{})[asdbv1.ConfKeyPort] = float64(1)

				pod := runningPod(clusterName+"-1-0", serverContainer(true))
				pod.Namespace = namespace
				pod.Labels = utils.LabelsForAerospikeCluster(clusterName)
				pod.Status.PodIP = "127.0.0.1"

				r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, pod)
				r.computedState.revisionChangedRackIDs = tt.revisionChanged

				res := r.waitForMultipleNodesSafeStopReady(
					t.Context(), []*corev1.Pod{pod}, sets.New[string](), 0, tt.drain,
				)

				require.Error(t, res.Err)
				require.Equal(t, tt.wantSent, strings.Contains(res.Err.Error(), setMFDCmd))
			})
		})
	}
}

// - Test the transient failures and recovery with retry
// - Deleted pod should abort the retry loop
func TestMarkPodCheckpointParked(t *testing.T) {
	const containerID = "containerd://park-1111"

	newParkedPod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod-0", Namespace: namespace},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: asdbv1.AerospikeServerContainerName, ContainerID: containerID},
				},
			},
		}
	}

	t.Run("a transient patch failure is retried and the annotation still lands", func(t *testing.T) {
		pod := newParkedPod()
		failedOnce := false

		r := newTestReconciler(t, newTestAerospikeCluster(namespace, clusterName), &interceptor.Funcs{
			Patch: func(
				ctx context.Context, c client.WithWatch, obj client.Object,
				patch client.Patch, opts ...client.PatchOption,
			) error {
				if !failedOnce {
					failedOnce = true
					return errors.New("simulated transient API failure")
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		}, pod)

		r.markPodCheckpointParked(context.TODO(), pod)

		var got corev1.Pod

		require.NoError(t, r.Get(context.TODO(), client.ObjectKeyFromObject(pod), &got))
		require.Equal(t, containerID, got.Annotations[asdbv1.IndexCheckpointParkedAnnotation],
			"the retried patch must still carry the annotation — an empty second patch is the regression")
	})

	t.Run("a deleted pod stops the retry immediately", func(t *testing.T) {
		pod := newParkedPod()
		patchCalls := 0

		r := newTestReconciler(t, newTestAerospikeCluster(namespace, clusterName), &interceptor.Funcs{
			Patch: func(
				ctx context.Context, c client.WithWatch, obj client.Object,
				patch client.Patch, opts ...client.PatchOption,
			) error {
				patchCalls++
				return k8serrors.NewNotFound(corev1.Resource("pods"), obj.GetName())
			},
		})

		r.markPodCheckpointParked(context.TODO(), pod)

		require.Equal(t, 1, patchCalls, "NotFound must not be retried")
	})
}

// TestSplitCheckpointNamespaces pins the eligible/skip partition — AKO's entire contribution to the checkpoint decision
// The data-size arm is the one worth pinning hardest. A checkpoint written under the old
// stripe geometry cannot be used by the replacement pod, and depending on what survived
// the server either comes up empty or REFUSES TO BOOT.
func TestSplitCheckpointNamespaces(t *testing.T) {
	const ckptPath = "/mnt/index-ckpt"

	// memNS is a shadowless in-memory namespace — the only kind that can carry data-size.
	memNS := func(name string, dataSize int, skip bool) map[string]any {
		ns := map[string]interface{}{
			asdbv1.ConfKeyName: name,
			asdbv1.ConfKeyStorageEngine: map[string]interface{}{
				"type":                 "memory",
				asdbv1.ConfKeyDataSize: dataSize,
			},
		}
		if skip {
			ns[asdbv1.ConfKeySkipCheckpoint] = true
		}

		return ns
	}

	// deviceNS carries no data-size at all: the key is legal only without storage backing.
	deviceNS := func(name string) map[string]interface{} {
		return map[string]interface{}{
			asdbv1.ConfKeyName: name,
			asdbv1.ConfKeyStorageEngine: map[string]interface{}{
				"type":    "device",
				"devices": []interface{}{"/test/dev/xvdf"},
			},
		}
	}

	conf := func(path string, namespaces ...map[string]interface{}) map[string]interface{} {
		nsList := make([]interface{}, 0, len(namespaces))
		for _, ns := range namespaces {
			nsList = append(nsList, ns)
		}

		aeroConf := map[string]interface{}{
			asdbv1.ConfKeyNamespace: nsList,
			asdbv1.ConfKeyService:   map[string]interface{}{},
		}
		if path != "" {
			aeroConf[asdbv1.ConfKeyService].(map[string]interface{})[asdbv1.ConfKeyServiceIndexCheckpointPath] = path
		}

		return aeroConf
	}

	const (
		oldSize = 1073741824
		newSize = 536870912
	)

	const altCkptPath = "/mnt/index-ckpt-alt"

	tests := []struct {
		name          string
		running, spec map[string]interface{}
		wantEligible  []string
		wantSkip      []string
	}{
		{
			name:         "nothing changed - every namespace stays eligible",
			running:      conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			spec:         conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			wantEligible: []string{"ckpt", "test"},
		},
		{
			// Only the resized namespace is opted out: the device-backed one is untouched
			name:         "data-size changed - only that namespace is skipped",
			running:      conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			spec:         conf(ckptPath, memNS("ckpt", newSize, false), deviceNS("test")),
			wantEligible: []string{"test"},
			wantSkip:     []string{"ckpt"},
		},
		{
			// Gaining storage backing shows up as data-size DISAPPEARING, and is equally
			// fatal to the checkpoint: the replacement takes the durably-backed hydrate
			// arm, whose gate a brand-new backing cannot satisfy.
			name:         "in-memory namespace gained storage backing - skipped",
			running:      conf(ckptPath, memNS("ckpt", oldSize, false)),
			spec:         conf(ckptPath, deviceNS("ckpt")),
			wantEligible: nil,
			wantSkip:     []string{"ckpt"},
		},
		{
			name:         "namespace removed from the CR - skipped",
			running:      conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			spec:         conf(ckptPath, deviceNS("test")),
			wantEligible: []string{"test"},
			wantSkip:     []string{"ckpt"},
		},
		{
			// A namespace the running server does not have yet is not AKO's to save, and
			// the server copies it regardless once it is live.
			name:         "namespace added to the CR - not in the running config, ignored",
			running:      conf(ckptPath, deviceNS("test")),
			spec:         conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			wantEligible: []string{"test"},
		},
		{
			name:         "skip-checkpoint set in the CR - skipped",
			running:      conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			spec:         conf(ckptPath, memNS("ckpt", oldSize, true), deviceNS("test")),
			wantEligible: []string{"test"},
			wantSkip:     []string{"ckpt"},
		},
		{
			// The path is cluster-wide, so moving it invalidates EVERY checkpoint at once.
			// Distinct from the per-namespace arms: an empty eligible set short-circuits
			// checkpoint-save entirely, so nothing parks.
			name:     "checkpoint path moved - every namespace is skipped",
			running:  conf(ckptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			spec:     conf(altCkptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			wantSkip: []string{"ckpt", "test"},
		},
		{
			// The pod restarted onto the new path in an earlier batch. Judged against the
			// rack status this reads as a path move and loses the checkpoint; judged
			// against the pod, there is no divergence left to skip for.
			name:         "pod already restarted onto the new path - still eligible",
			running:      conf(altCkptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			spec:         conf(altCkptPath, memNS("ckpt", oldSize, false), deviceNS("test")),
			wantEligible: []string{"ckpt", "test"},
		},
		{
			name:         "pod already restarted onto the new data-size - still eligible",
			running:      conf(ckptPath, memNS("ckpt", newSize, false), deviceNS("test")),
			spec:         conf(ckptPath, memNS("ckpt", newSize, false), deviceNS("test")),
			wantEligible: []string{"ckpt", "test"},
		},
		{
			name:    "feature off in the running config - nothing to do",
			running: conf("", memNS("ckpt", oldSize, false)),
			spec:    conf("", memNS("ckpt", oldSize, false)),
		},
		{
			// The CR turns the feature on in the same apply as a restart-class change. The
			// running server resolves no path, so there is nothing to save and nothing to
			// send — the save would only be rejected.
			name:    "feature being enabled - running config resolves no path",
			running: conf("", memNS("ckpt", oldSize, false)),
			spec:    conf(ckptPath, memNS("ckpt", oldSize, false)),
		},
	}

	r := newTestReconciler(t, newTestAerospikeCluster(namespace, clusterName), &interceptor.Funcs{})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eligible, skip := r.splitCheckpointNamespaces(tt.running, tt.spec)

			require.ElementsMatch(t, tt.wantEligible, eligible, "eligible namespaces")
			require.ElementsMatch(t, tt.wantSkip, skip, "skipped namespaces")
		})
	}
}

// TestCheckpointDone pins that the wait is driven entirely by what the server reports —
// no expected set — so a namespace AKO does not know about still holds the pod back.
func TestCheckpointDone(t *testing.T) {
	status := func(state string) deployment.CheckpointNamespaceStatus {
		return deployment.CheckpointNamespaceStatus{State: state}
	}

	response := func(nss map[string]deployment.CheckpointNamespaceStatus) deployment.CheckpointResponse {
		return deployment.CheckpointResponse{Namespaces: nss}
	}

	tests := []struct {
		resp         deployment.CheckpointResponse
		name         string
		wantFailed   []string
		expectedDone bool
	}{
		{
			name:         "all done",
			resp:         response(map[string]deployment.CheckpointNamespaceStatus{"a": status(deployment.CheckpointStateDone)}),
			expectedDone: true,
		},
		{
			// One still copying holds the whole pod back — the anti-premature-delete rule.
			name: "one still copying blocks the pod",
			resp: response(map[string]deployment.CheckpointNamespaceStatus{
				"a": status(deployment.CheckpointStateDone),
				"b": status(deployment.CheckpointStateCopying),
			}),
			expectedDone: false,
		},
		{
			name: "failed namespaces are reported but terminal",
			resp: response(map[string]deployment.CheckpointNamespaceStatus{
				"a": status(deployment.CheckpointStateDone),
				"b": status(deployment.CheckpointStateFailed),
			}),
			expectedDone: true,
			wantFailed:   []string{"b"},
		},
		{
			// An unrecognised state must NOT count as terminal.
			name:         "unknown state is not terminal",
			resp:         response(map[string]deployment.CheckpointNamespaceStatus{"a": status("verifying")}),
			expectedDone: false,
		},
		{
			// A node whose namespaces have ALL opted out parks without writing anything and
			// reports no namespace record. It is done and must be deleted — it has left the
			// cluster. Reading an empty response as "nothing to do" strands it until its
			// park times out.
			name: "parked with no namespaces is done",
			resp: deployment.CheckpointResponse{
				Namespaces: map[string]deployment.CheckpointNamespaceStatus{},
				IsParked:   true,
				ParkMS:     1500,
			},
			expectedDone: true,
		},
		{
			// Vacuously done. The caller screens this out before reaching here — empty and
			// NOT parked is a restarted asd, so there is nothing to delete.
			name:         "no statuses",
			resp:         response(map[string]deployment.CheckpointNamespaceStatus{}),
			expectedDone: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			done, failed := checkpointDone(tt.resp)

			if done != tt.expectedDone {
				t.Fatalf("checkpointDone() done = %v, expected %v", done, tt.expectedDone)
			}

			if len(failed) != len(tt.wantFailed) {
				t.Errorf("failedNSs = %v, expected %v", failed, tt.wantFailed)
			}
		})
	}
}
