package cluster

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
)

func newTestRackState(aeroCluster *asdbv1.AerospikeCluster) *RackState {
	return &RackState{
		Rack: &aeroCluster.Spec.RackConfig.Racks[0],
		Size: aeroCluster.Spec.Size,
	}
}

// rackPodLabels returns the labels that getOrderedRackPodList uses to find pods
// for a given cluster+rack.
func rackPodLabels(clusterName string, rackID int) map[string]string {
	return utils.LabelsForAerospikeClusterRack(clusterName, rackID, "")
}

// imageFailedPod returns a pod in ErrImagePull waiting state.
func imageFailedPod(name, namespace, clusterName string, rackID int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    rackPodLabels(clusterName, rackID),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: asdbv1.AerospikeServerContainerName,
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"},
					},
				},
			},
		},
	}
}

// crashLoopPod returns a pod whose server container is in CrashLoopBackOff.
//
//nolint:unparam // for future use
func crashLoopServerPod(name, namespace, clusterName string, rackID int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    rackPodLabels(clusterName, rackID),
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{serverCrashLoopContainer()},
		},
	}
}

// sidecarCrashPod returns a pod with a healthy server but a crashing sidecar.
func sidecarCrashPod(name, namespace, clusterName string, rackID int) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    rackPodLabels(clusterName, rackID),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				serverContainer(true),
				sidecarContainer("sidecar", false, true),
			},
		},
	}
}

// TestCheckPodsFailedAfterRackOp validates that checkPodsFailedAfterRackOp
// blocks scale-up when existing pods are in a terminal failure state, honouring
// the IgnoreSidecarFailure flag. The pre-flight check was moved from
// scaleUpRack into checkPodsFailedAfterRackOp (called from
// upgradeOrRollingRestartRack) so that scale-up is only deferred when a
// pod-level operation was also performed in the same reconcile cycle.
func TestCheckPodsFailedAfterRackOp(t *testing.T) {
	const rackID = 1

	// clusterWith builds a test AerospikeCluster with the given IgnoreSidecarFailure value.
	clusterWith := func(ignoreSidecar bool) *asdbv1.AerospikeCluster {
		ac := newTestAerospikeCluster(namespace, clusterName)
		ac.Spec.IgnoreSidecarFailure = &ignoreSidecar

		return ac
	}

	rackState := &RackState{
		Rack: &asdbv1.Rack{ID: rackID},
		Size: 2,
	}
	noIgnorables := sets.New[string]()

	t.Run("blocked: server container ErrImagePull with IgnoreSidecarFailure=false", func(t *testing.T) {
		pod := imageFailedPod(clusterName+"-1-0", namespace, clusterName, rackID)
		r := newTestReconciler(t, clusterWith(false), &interceptor.Funcs{}, pod)

		res := r.checkPodsFailedAfterRackOp(context.Background(), rackState, noIgnorables)

		require.False(t, res.IsSuccess)
	})

	t.Run("blocked: server container CrashLoopBackOff with IgnoreSidecarFailure=false", func(t *testing.T) {
		pod := crashLoopServerPod(clusterName+"-1-0", namespace, clusterName, rackID)
		r := newTestReconciler(t, clusterWith(false), &interceptor.Funcs{}, pod)

		res := r.checkPodsFailedAfterRackOp(context.Background(), rackState, noIgnorables)

		require.False(t, res.IsSuccess)
	})

	t.Run("blocked: server container CrashLoopBackOff with IgnoreSidecarFailure=true", func(t *testing.T) {
		pod := crashLoopServerPod(clusterName+"-1-0", namespace, clusterName, rackID)
		r := newTestReconciler(t, clusterWith(true), &interceptor.Funcs{}, pod)

		res := r.checkPodsFailedAfterRackOp(context.Background(), rackState, noIgnorables)

		require.False(t, res.IsSuccess,
			"server container failure must block even when IgnoreSidecarFailure=true")
	})

	t.Run("blocked: crashing sidecar with IgnoreSidecarFailure=false", func(t *testing.T) {
		pod := sidecarCrashPod(clusterName+"-1-0", namespace, clusterName, rackID)
		r := newTestReconciler(t, clusterWith(false), &interceptor.Funcs{}, pod)

		res := r.checkPodsFailedAfterRackOp(context.Background(), rackState, noIgnorables)

		require.False(t, res.IsSuccess)
	})

	t.Run("allowed: crashing sidecar with IgnoreSidecarFailure=true", func(t *testing.T) {
		pod := sidecarCrashPod(clusterName+"-1-0", namespace, clusterName, rackID)
		r := newTestReconciler(t, clusterWith(true), &interceptor.Funcs{}, pod)

		res := r.checkPodsFailedAfterRackOp(context.Background(), rackState, noIgnorables)

		require.True(t, res.IsSuccess,
			"crashing sidecar must not block when IgnoreSidecarFailure=true")
	})

	t.Run("allowed: ignorable pod is skipped", func(t *testing.T) {
		podName := clusterName + "-1-0"
		pod := crashLoopServerPod(podName, namespace, clusterName, rackID)
		r := newTestReconciler(t, clusterWith(false), &interceptor.Funcs{}, pod)

		ignorables := sets.New(podName)
		res := r.checkPodsFailedAfterRackOp(context.Background(), rackState, ignorables)

		require.True(t, res.IsSuccess,
			"pod in ignorablePodNames must be skipped regardless of its state")
	})
}

// TestCreateEmptyRack_NilSTSOnCreateFailure reproduces the KO-586 panic: forcing the
// StatefulSet Create call to fail drives createSTS down the `return nil, err` path
// (statefulset.go), and createEmptyRack must handle that nil result without panicking.
func TestCreateEmptyRack_NilSTSOnCreateFailure(t *testing.T) {
	aeroCluster := newTestAerospikeCluster("test-ns", "test-cluster")
	rackState := newTestRackState(aeroCluster)

	createErr := fmt.Errorf("simulated create failure")

	var stsDeleteAttempted bool

	r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{
		Create: func(
			ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption,
		) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				return createErr
			}

			return c.Create(ctx, obj, opts...)
		},
		Delete: func(
			ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption,
		) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				stsDeleteAttempted = true
			}

			return c.Delete(ctx, obj, opts...)
		},
	})

	require.NotPanics(t, func() {
		found, res := r.createEmptyRack(context.TODO(), rackState)

		require.Nil(t, found)
		require.False(t, res.IsSuccess)
	})

	// No StatefulSet was ever created, so there is nothing to clean up.
	require.False(t, stsDeleteAttempted, "deleteSTS should not be invoked when createSTS never created a StatefulSet")
}

// TestCreateEmptyRack_NilSTSOnOwnerRefFailure covers the other nil-returning error path in
// createSTSConfigMap (controllerutil.SetControllerReference failing before r.Create is ever reached),
// to confirm the nil guard in createEmptyRack isn't narrowly coupled to just one failure site.
func TestCreateEmptyRack_NilSTSOnOwnerRefFailure(t *testing.T) {
	aeroCluster := newTestAerospikeCluster("test-ns", "test-cluster")
	rackState := newTestRackState(aeroCluster)

	// A scheme with no registered types makes SetControllerReference fail immediately,
	// before either the ConfigMap or the StatefulSet is ever created.
	r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{})
	r.Scheme = runtime.NewScheme()

	require.NotPanics(t, func() {
		found, res := r.createEmptyRack(context.TODO(), rackState)

		require.Nil(t, found)
		require.False(t, res.IsSuccess)
	})
}

// TestCreateEmptyRack_DeletesSTSWhenReadinessFails covers the case createEmptyRack's nil
// guard must not accidentally suppress: createSTS creates the StatefulSet successfully
// (r.Create succeeds) but then fails, here via waitForSTSToBeReady, returning a non-nil
// StatefulSet alongside a non-nil error. createEmptyRack must call deleteSTS to roll back
// the StatefulSet it just created.
func TestCreateEmptyRack_DeletesSTSWhenReadinessFails(t *testing.T) {
	aeroCluster := newTestAerospikeCluster("test-ns", "test-cluster")
	rackState := newTestRackState(aeroCluster)

	var stsDeleteAttempted bool

	r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{
		Delete: func(
			ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption,
		) error {
			if _, ok := obj.(*appsv1.StatefulSet); ok {
				stsDeleteAttempted = true
			}

			return c.Delete(ctx, obj, opts...)
		},
	})

	// Pre-create the StatefulSet's pod-0 in a Failed phase so waitForSTSToBeReady
	// (invoked by createSTS right after the StatefulSet is created) fails immediately via
	// utils.CheckPodFailed, instead of polling for pod readiness for up to 3 minutes.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster-1-0",
			Namespace: "test-ns",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
		},
	}
	require.NoError(t, r.Create(context.TODO(), pod))

	found, res := r.createEmptyRack(context.TODO(), rackState)

	require.Nil(t, found)
	require.False(t, res.IsSuccess)
	require.True(t, stsDeleteAttempted,
		"deleteSTS should be invoked to roll back the StatefulSet created before readiness failed")

	err := r.Get(context.TODO(), types.NamespacedName{Name: "test-cluster-1", Namespace: "test-ns"}, &appsv1.StatefulSet{})
	require.Error(t, err, "the StatefulSet created by createSTS should have been deleted by the cleanup path")
}

// TestIsVolumeAttachmentRemoved validates the volume-attachment-removed detection used by
// isRackStorageUpdatedInAeroCluster. Key invariants after the allConfiguredInitContainers
// refactor:
//
//  1. The aerospike-init container is never in configuredContainers, so its volume mounts
//     are always skipped — no rolling restart is triggered by init-container mount changes.
//  2. User-defined init containers ARE in configuredContainers; removing a volume from their
//     mounts does trigger a rolling restart.
//  3. Injected init containers (not in configuredContainers) are always skipped.
func TestIsVolumeAttachmentRemoved(t *testing.T) {
	newReconciler := func(ac *asdbv1.AerospikeCluster) *SingleClusterReconciler {
		return newTestReconciler(t, ac, &interceptor.Funcs{})
	}

	newAC := func() *asdbv1.AerospikeCluster {
		return newTestAerospikeCluster(namespace, clusterName)
	}

	pvVolumeSpec := func(name string) asdbv1.VolumeSpec {
		return asdbv1.VolumeSpec{
			Name: name,
			Source: asdbv1.VolumeSource{
				PersistentVolume: &asdbv1.PersistentVolumeSpec{
					VolumeMode: corev1.PersistentVolumeFilesystem,
				},
			},
			Aerospike: &asdbv1.AerospikeServerVolumeAttachment{Path: "/opt/aerospike/" + name},
		}
	}

	cmVolumeSpec := func(name string) asdbv1.VolumeSpec {
		return asdbv1.VolumeSpec{
			Name:   name,
			Source: asdbv1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{}},
		}
	}

	t.Run("aerospike-init container mounts are never flagged as removed", func(t *testing.T) {
		// A pod whose aerospike-init container has a volume mount for "data-vol".
		// Even though "data-vol" is absent from allConfiguredInitContainers, the
		// aerospike-init container itself is not in configuredContainers so it is
		// skipped entirely.
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name: asdbv1.AerospikeInitContainerName,
						VolumeMounts: []corev1.VolumeMount{
							{Name: "data-vol", MountPath: "/workdir/filesystem-volumes/data-vol"},
						},
					},
				},
			},
		}

		r := newReconciler(newAC())

		// configuredContainers does NOT contain aerospike-init (post-refactor).
		removed := r.isVolumeAttachmentRemoved(
			[]asdbv1.VolumeSpec{pvVolumeSpec("data-vol")},
			nil,
			[]string{},
			pod.Spec.InitContainers,
			true,
		)

		require.False(t, removed,
			"aerospike-init mounts must never trigger a rolling restart — the container is not in configuredContainers")
	})

	t.Run("user-defined init container volume present in storage — no restart", func(t *testing.T) {
		const customInit = "my-custom-init"

		vol := cmVolumeSpec("cfg-vol")
		vol.InitContainers = []asdbv1.VolumeAttachment{
			{ContainerName: customInit, Path: "/cfg"},
		}

		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name:         customInit,
						VolumeMounts: []corev1.VolumeMount{{Name: "cfg-vol", MountPath: "/cfg"}},
					},
				},
			},
		}

		r := newReconciler(newAC())

		removed := r.isVolumeAttachmentRemoved(
			[]asdbv1.VolumeSpec{vol},
			nil,
			[]string{customInit},
			pod.Spec.InitContainers,
			true,
		)

		require.False(t, removed, "volume still present in storage must not trigger a rolling restart")
	})

	t.Run("user-defined init container volume removed from storage — rolling restart triggered", func(t *testing.T) {
		const customInit = "my-custom-init"

		// Pod still has cfg-vol mounted, but storage no longer lists it.
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name:         customInit,
						VolumeMounts: []corev1.VolumeMount{{Name: "cfg-vol", MountPath: "/cfg"}},
					},
				},
			},
		}

		r := newReconciler(newAC())

		// rackStatusVolumes contains cfg-vol so the operator knows it was previously managed.
		removed := r.isVolumeAttachmentRemoved(
			[]asdbv1.VolumeSpec{},
			[]asdbv1.VolumeSpec{cmVolumeSpec("cfg-vol")},
			[]string{customInit},
			pod.Spec.InitContainers,
			true,
		)

		require.True(t, removed,
			"volume removed from storage while still mounted in a user-defined init container must trigger a rolling restart")
	})

	t.Run("injected init container is always skipped — no restart", func(t *testing.T) {
		// An injected container (e.g. Istio) mounts a volume not in storage.
		pod := &corev1.Pod{
			Spec: corev1.PodSpec{
				InitContainers: []corev1.Container{
					{
						Name:         "istio-init",
						VolumeMounts: []corev1.VolumeMount{{Name: "injected-vol", MountPath: "/etc/istio"}},
					},
				},
			},
		}

		r := newReconciler(newAC())

		// configuredContainers does not include "istio-init".
		removed := r.isVolumeAttachmentRemoved(
			[]asdbv1.VolumeSpec{},
			nil,
			[]string{},
			pod.Spec.InitContainers,
			true,
		)

		require.False(t, removed, "injected init container mounts must never trigger a rolling restart")
	})
}

// TestIsVolumeAttachmentAddedOrUpdatedWorkDirRestore covers when the restore sub-path mount makes a pod restart.
func TestIsVolumeAttachmentAddedOrUpdatedWorkDirRestore(t *testing.T) {
	const (
		workDir    = "/opt/aerospike"
		volumeName = "workdir"
	)

	r := newTestReconciler(t, newTestAerospikeCluster(namespace, clusterName), &interceptor.Funcs{})

	podMounts := func(subDirs ...string) []corev1.Container {
		mounts := make([]corev1.VolumeMount, 0, len(subDirs))
		for _, dir := range subDirs {
			mounts = append(mounts, corev1.VolumeMount{
				Name: volumeName, MountPath: filepath.Join(workDir, dir), SubPath: dir,
			})
		}

		return []corev1.Container{{Name: asdbv1.AerospikeServerContainerName, VolumeMounts: mounts}}
	}

	backupRestore := []string{asdbv1.PreviewFeatureBackupRestore}
	smdUsr := podMounts(asdbv1.WorkDirSubPathSmd, asdbv1.WorkDirSubPathUsr)
	smdUsrRestore := podMounts(asdbv1.WorkDirSubPathSmd, asdbv1.WorkDirSubPathUsr, asdbv1.WorkDirSubPathRestore)

	tests := []struct {
		name            string
		previewFeatures []string
		podContainers   []corev1.Container
		want            bool
	}{
		// An operator upgrade must not restart a cluster that does not use the preview.
		{name: "no flag, no restore mount", podContainers: smdUsr, want: false},
		{name: "flag added, restore mount missing", previewFeatures: backupRestore, podContainers: smdUsr, want: true},
		{name: "flag set, restore mount present", previewFeatures: backupRestore, podContainers: smdUsrRestore},
		// The extra mount alone is not a change; removing the flag restarts the pod through the --preview args.
		{name: "flag removed, restore mount present", podContainers: smdUsrRestore, want: false},
		{
			name: "legacy pod mounting the whole work directory", previewFeatures: backupRestore,
			podContainers: []corev1.Container{{
				Name:         asdbv1.AerospikeServerContainerName,
				VolumeMounts: []corev1.VolumeMount{{Name: volumeName, MountPath: workDir}},
			}},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, r.isVolumeAttachmentAddedOrUpdated(volumeName,
				getWorkDirSubPathVolumeMounts(workDir, tc.previewFeatures), tc.podContainers, workDir))
		})
	}
}
