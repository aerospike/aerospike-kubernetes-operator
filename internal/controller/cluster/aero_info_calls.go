/*
Copyright 2024 The aerospike-operator Authors.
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
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	as "github.com/aerospike/aerospike-client-go/v8"
	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/jsonpatch"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	"github.com/aerospike/aerospike-management-lib/asconfig"
	"github.com/aerospike/aerospike-management-lib/deployment"
	"github.com/aerospike/aerospike-management-lib/info"
)

// ------------------------------------------------------------------------------------
// Aerospike helper
// ------------------------------------------------------------------------------------

// waitForMultipleNodesSafeStopReady waits until the input pods are safe to stop.
// ignorablePodNames are pods whose Aerospike server is unreachable and are
// skipped from cluster-operation queries (host connections, roster, quiesce).
// Pods with a running server but a failing sidecar are not in this set; they are
// included in all cluster-operation calls since their servers are still reachable.
//
// migrateFillDelay is the target migrate-fill-delay value; drainBeforeStability controls whether
// MFD is zeroed before the stability check. Both are computed by mfdDelayForRestart (rolling
// restart / upgrade) or set directly by the scale-down path.
//
//   - drainBeforeStability == true, migrateFillDelay > 0 (rolling restart with override or
//     DeleteLocalStorageOnRestart): MFD was transiently raised by the previous iteration; zero it
//     first so that fills held from the previous quiesce can drain, then raise to migrateFillDelay
//     before the next quiesce to suppress fills for the upcoming pod restart.
//   - drainBeforeStability == true, migrateFillDelay == 0 (scale-down): zero MFD before the
//     stability check so that any fills held from a prior rolling restart (or a previous
//     scale-down step) can drain quickly. MFD is never raised before quiesce — once a node is
//     permanently removed we want fills to proceed immediately.
//   - drainBeforeStability == false (non-drain path): set MFD to migrateFillDelay (configMFD or
//     0) before the stability check. This corrects any stale elevated MFD left by a previous
//     batch — e.g. when a warm-only batch follows a podRestart batch that raised the override.
//     The DynamicMigrateFillDelay guard skips the call when MFD is already at the correct value.
//     MFD is not raised again before quiesce on this path (it is already at migrateFillDelay).
func (r *SingleClusterReconciler) waitForMultipleNodesSafeStopReady(
	ctx context.Context, pods []*corev1.Pod, ignorablePodNames sets.Set[string],
	migrateFillDelay uint32, drainBeforeStability bool,
) common.ReconcileResult {
	if len(pods) == 0 {
		return common.ReconcileSuccess()
	}

	// Wait for all non-ignorable pods to have their Aerospike server containers
	// ready before making any cluster-level info calls. This replaces the old
	// waitForAllSTSToBeReady pre-check (which required full pod readiness
	// including sidecars). Server-only readiness is sufficient here — sidecar
	// failures do not prevent the server from accepting info calls. The wait
	// uses the same blocking-retry semantics (up to 18×10s) so that a pod which
	// was just restarted in a previous batch has time to bring its server up
	// before we attempt the migration/quiesce checks.
	if err := r.waitForAllAerospikeServersReady(ctx, ignorablePodNames); err != nil {
		return common.ReconcileError(
			fmt.Errorf("wait for Aerospike server containers across all StatefulSets to be ready: %w", err),
		)
	}

	// This doesn't make actual connection, only objects having connection info are created
	allHostConns, err := r.newAllHostConnWithOption(ctx, ignorablePodNames)
	if err != nil {
		return common.ReconcileError(fmt.Errorf(
			"get host connections for cluster nodes: %w", err))
	}

	// Safety guard: if the cluster is degraded (some pods are failed/ignorable) and
	// fewer than 2 reachable nodes remain, every downstream check produces a false
	// positive on a degraded view:
	//   - IsClusterAndStable → true  (Aerospike reforms as a 1-node cluster)
	//   - waitForMigrationToComplete → true  (0 pending migrations on 1 node)
	//   - InfoQuiesce → silent skip  (len(hostIDs) < 2 in management lib)
	// None of those signals is safe to act on when the cluster is degraded.
	// Genuine size-1 clusters are not affected: ignorablePodNames is empty there.
	if len(allHostConns) < 2 && ignorablePodNames.Len() > 0 {
		return common.ReconcileError(fmt.Errorf(
			"cluster is degraded: %d failed/ignorable pod(s) excluded, only %d reachable node(s) remain; "+
				"refusing to proceed to prevent data loss — recover the failed Pods first",
			ignorablePodNames.Len(), len(allHostConns),
		))
	}

	policy := r.getClientPolicy(ctx)

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "WaitMigration",
		"[rack-%s] Waiting for migrations to complete", pods[0].Labels[asdbv1.AerospikeRackIDLabel],
	)

	// Bring MFD to the right value before the stability check:
	//   drainBeforeStability=true  (override / DeleteLocalStorageOnRestart / scale-down path):
	//     zero MFD so that fills held from the previous quiesce can drain freely.
	//   drainBeforeStability=false (non-drain path):
	//     set MFD to migrateFillDelay (configMFD or 0) to correct any stale value left by a
	//     previous batch — e.g. when a warm-only batch follows a podRestart batch that raised the
	//     override. The DynamicMigrateFillDelay guard skips the call when MFD is already correct.
	var preStabilityMFD uint32
	if !drainBeforeStability {
		preStabilityMFD = migrateFillDelay
	}

	// A rack revision change creates pods between scale-down steps. They start with the configured
	// MFD, which DynamicMigrateFillDelay doesn't show, so zero every node on each step. Checked for
	// any rack, because a new pod in one rack also delays migrations for the others.
	force := drainBeforeStability && r.computedState.revisionChangedRackIDs.Len() > 0

	if res := r.setMigrateFillDelay(
		ctx, policy, preStabilityMFD, ignorablePodNames, allHostConns, force,
	); !res.IsSuccess {
		return res
	}

	// Check for cluster stability
	if res := r.waitForClusterStability(policy, allHostConns); !res.IsSuccess {
		return res
	}

	if asdbv1.IsClusterSCEnabled(r.aeroCluster) {
		// Setup roster after migration.
		if err = r.getAndSetRoster(ctx, policy, r.aeroCluster.Spec.RosterNodeBlockList, ignorablePodNames); err != nil {
			r.Log.Error(err, "Failed to set roster for cluster, will requeue")
			return common.ReconcileRequeueAfter(1)
		}

		// A roster change can trigger a second wave of data-rebalancing migrations.
		// Wait for the cluster to stabilise again before quiescing nodes.
		if res := r.waitForClusterStability(policy, allHostConns); !res.IsSuccess {
			return res
		}
	}

	// Raise MFD to migrateFillDelay before quiesce. Only applies on the drain path
	// (drainBeforeStability=true) where MFD was zeroed above and needs to be raised to the
	// override value to suppress fills while the pod is absent. On the non-drain path MFD was
	// already set to migrateFillDelay before stability, so this is intentionally skipped.
	if drainBeforeStability && migrateFillDelay > 0 {
		if res := r.setMigrateFillDelay(
			ctx, policy, migrateFillDelay, ignorablePodNames, allHostConns, false,
		); !res.IsSuccess {
			return res
		}
	}

	if err := r.quiescePods(ctx, policy, allHostConns, pods, ignorablePodNames); err != nil {
		return common.ReconcileError(err)
	}

	return common.ReconcileSuccess()
}

// waitForMigrationToComplete waits for the migration to complete on all the nodes in the cluster.
func (r *SingleClusterReconciler) waitForMigrationToComplete(ctx context.Context, policy *as.ClientPolicy,
	ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	// This doesn't make actual connection, only objects having connection info are created
	allHostConns, err := r.newAllHostConnWithOption(ctx, ignorablePodNames)
	if err != nil {
		return common.ReconcileError(fmt.Errorf(
			"get host connections for cluster nodes: %w", err))
	}

	r.Log.Info("Waiting for migration to complete")

	return r.waitForClusterStability(policy, allHostConns)
}

func (r *SingleClusterReconciler) quiescePods(
	ctx context.Context,
	policy *as.ClientPolicy, allHostConns []*deployment.HostConn, pods []*corev1.Pod, ignorablePodNames sets.Set[string],
) error {
	podList := make([]corev1.Pod, 0, len(pods))

	for idx := range pods {
		podList = append(podList, *pods[idx])
	}

	selectedHostConns, err := r.newPodsHostConnWithOption(podList, ignorablePodNames)
	if err != nil {
		return err
	}

	nodesNamespaces, err := deployment.GetClusterNamespaces(r.Log, r.getClientPolicy(ctx), allHostConns)
	if err != nil {
		return err
	}

	return deployment.InfoQuiesce(r.Log, policy, allHostConns, selectedHostConns, r.removedNamespaces(nodesNamespaces))
}

// reconcileCheckpointingPods completes any index-checkpoint park left in flight, cluster-wide.
// A parked node is an obligation rather than a divergence: checkpoint-save is a point of no
// return — the node has left the cluster and shut down its storage, so it cannot serve again
// without a restart, and no comparison of spec against status will say so. Whatever parked it
// may since have finished, been superseded, or been reverted; the pod must still be deleted.
// Running this before the racks reconcile means no later phase ever meets a parked pod: the
// safe-stop checks, scale-down and the batch logic all see either a healthy node or one that
// is on its way back.
func (r *SingleClusterReconciler) reconcileCheckpointingPods(
	ctx context.Context, rackStates []RackState,
) common.ReconcileResult {
	podList, err := r.getClusterPodList(ctx)
	if err != nil {
		return common.ReconcileError(err)
	}

	parked := make([]*corev1.Pod, 0, len(podList.Items))
	rackForPod := make(map[string]*RackState, len(podList.Items))

	for idx := range podList.Items {
		pod := &podList.Items[idx]

		checkpointing, stale := utils.IsPodCheckpointing(pod)
		if !checkpointing {
			if stale {
				r.Log.Info("Ignoring stale index checkpoint park annotation",
					"pod", utils.GetNamespacedName(pod))
			}

			continue
		}

		rackState := rackStateForPod(rackStates, pod)
		if rackState == nil {
			// Neither configured, mid-migration, nor being deleted — a pod from a rack the
			// operator no longer tracks at all. Nothing here can resolve its storage config,
			// so leave it: its park times out and the container restarts on its own.
			r.Log.Info("Checkpoint-parked Pod belongs to no known rack, leaving its park to time out",
				"pod", utils.GetNamespacedName(pod))

			continue
		}

		parked = append(parked, pod)
		rackForPod[pod.Name] = rackState
	}

	if len(parked) == 0 {
		return common.ReconcileSuccess()
	}

	r.Log.Info("Completing in-flight index checkpoints", "pods", getPodNames(parked))

	deleted, res := r.pollAndDeleteParkedPods(ctx, parked, rackForPod)

	// Record whatever was deleted even when the poll ended in an error or a requeue —
	// otherwise an on-demand operation never sees those restarts and re-parks the pods.
	if err := r.updateOperationStatus(ctx, nil, getPodNames(deleted)); err != nil {
		return common.ReconcileError(err)
	}

	if !res.IsSuccess {
		// Error, or the 60s requeue for pods still copying.
		return res
	}

	// Every park is discharged; settle the replacements before handing back to the racks.
	if result := r.ensurePodsRunningAndReady(ctx, deleted); !result.IsSuccess {
		return result
	}

	return common.ReconcileRequeueAfter(1)
}

// rackStateForPod matches a pod to its rack by the rack ID and revision labels.
func rackStateForPod(rackStates []RackState, pod *corev1.Pod) *RackState {
	rackID := pod.Labels[asdbv1.AerospikeRackIDLabel]
	revision := pod.Labels[asdbv1.AerospikeRackRevisionLabel]

	for idx := range rackStates {
		rackState := &rackStates[idx]
		if strconv.Itoa(rackState.Rack.ID) == rackID && rackState.Rack.Revision == revision {
			return rackState
		}
	}

	return nil
}

// TODO: Check only for migration
func (r *SingleClusterReconciler) waitForClusterStability(
	policy *as.ClientPolicy, allHostConns []*deployment.HostConn,
) common.ReconcileResult {
	const (
		maxRetry      = 6
		retryInterval = time.Second * 10
	)

	var (
		isStable bool
		err      error
	)

	// Wait for migration to finish. Wait for some time...
	for idx := 1; idx <= maxRetry; idx++ {
		r.Log.V(1).Info("Waiting for migrations to be zero")
		time.Sleep(retryInterval)

		// This should fail if coldstart is going on.
		// Info command in cold-starting node should give error, is it? confirm.

		isStable, err = deployment.IsClusterAndStable(
			r.Log, policy, allHostConns,
		)
		if err != nil {
			return common.ReconcileError(err)
		}

		if isStable {
			r.Log.V(1).Info("Cluster is now stable")
			break
		}
	}

	if !isStable {
		return common.ReconcileRequeueAfter(60)
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) tipClearHostname(
	ctx context.Context, pod *corev1.Pod, clearPodName string,
) error {
	asConn := r.newAsConn(pod)

	_, heartbeatTLSPort := asdbv1.GetHeartbeatTLSNameAndPort(r.aeroCluster.Spec.AerospikeConfig)
	if heartbeatTLSPort != nil {
		if err := asConn.TipClearHostname(
			r.getClientPolicy(ctx), getFQDNForPod(r.aeroCluster, clearPodName),
			int(*heartbeatTLSPort),
		); err != nil {
			return err
		}
	}

	heartbeatPort := asdbv1.GetHeartbeatPort(r.aeroCluster.Spec.AerospikeConfig)
	if heartbeatPort != nil {
		if err := asConn.TipClearHostname(
			r.getClientPolicy(ctx), getFQDNForPod(r.aeroCluster, clearPodName),
			int(*heartbeatPort),
		); err != nil {
			return err
		}
	}

	return nil
}

func (r *SingleClusterReconciler) alumniReset(ctx context.Context, pod *corev1.Pod) error {
	asConn := r.newAsConn(pod)
	return asConn.AlumniReset(r.getClientPolicy(ctx))
}

// newAllHostConnWithOption returns connections to all pods in the cluster skipping pods that are not running and
// present in ignorablePods.
func (r *SingleClusterReconciler) newAllHostConnWithOption(ctx context.Context, ignorablePodNames sets.Set[string]) (
	[]*deployment.HostConn, error,
) {
	podList, err := r.getClusterPodList(ctx)
	if err != nil {
		return nil, err
	}

	if len(podList.Items) == 0 {
		return nil, fmt.Errorf("cluster has no pods")
	}

	return r.newPodsHostConnWithOption(podList.Items, ignorablePodNames)
}

// newPodsHostConnWithOption returns connections to all pods given skipping pods that are not running and
// present in ignorablePods.
func (r *SingleClusterReconciler) newPodsHostConnWithOption(pods []corev1.Pod, ignorablePodNames sets.Set[string]) (
	[]*deployment.HostConn, error,
) {
	hostConns := make([]*deployment.HostConn, 0, len(pods))

	for idx := range pods {
		pod := &pods[idx]
		if utils.IsPodTerminating(pod) {
			continue
		}

		// A parked node has left the cluster and answers only the two checkpoint
		// commands, so including it would fail every caller's info call. Excluding it
		// is also what makes the expected size match the cluster_size the remaining
		// nodes report.
		if checkpointing, _ := utils.IsPodCheckpointing(pod); checkpointing {
			r.Log.V(1).Info("Excluding checkpoint-parked Pod from cluster info calls",
				"pod", utils.GetNamespacedName(pod))

			continue
		}

		// Only the Aerospike server container needs to be running to accept info calls.
		// Sidecar failures do not prevent the server from being reachable.
		if !utils.IsAerospikeServerReady(pod) {
			if ignorablePodNames.Has(pod.Name) {
				// This pod's aerospike server is not running and it is marked ignorable.
				r.Log.Info(
					"Ignoring info call on Pod with non-running server container", "pod", utils.GetNamespacedName(pod),
				)

				continue
			}

			return nil, fmt.Errorf("pod %s server container is not running", utils.GetNamespacedNameString(pod))
		}

		asConn := r.newAsConn(pod)
		host := hostID(asConn.AerospikeHostName, asConn.AerospikePort)

		hostConn := deployment.NewHostConn(asConn.Log, host, asConn)
		hostConns = append(hostConns, hostConn)
	}

	return hostConns, nil
}

func (r *SingleClusterReconciler) newAsConn(pod *corev1.Pod) *deployment.ASConn {
	// Use pod IP and direct service port from within the operator for info calls.
	tlsName, port := r.getServiceTLSNameAndPortIfConfigured()

	if tlsName == "" || port == nil {
		port = asdbv1.GetServicePort(r.aeroCluster.Spec.AerospikeConfig)
	}

	host := pod.Status.PodIP
	asConn := &deployment.ASConn{
		AerospikeHostName: host,
		AerospikePort:     int(*port),
		AerospikeTLSName:  tlsName,
		Log:               r.Log.WithValues("pod", utils.GetNamespacedName(pod)),
	}

	return asConn
}

func hostID(hostName string, hostPort int) string {
	return net.JoinHostPort(hostName, strconv.Itoa(hostPort))
}

// setMigrateFillDelay sets the migrate-fill-delay on all cluster nodes to delay fill migrations.
// The caller is responsible for resolving delay (e.g. via GetMigrateFillDelay for the
// config-driven value, or a literal 0 for scale-down resets).
//
// hostConns may be passed by callers that have already built the connection list (e.g.
// waitForMultipleNodesSafeStopReady) to avoid a redundant pod-list fetch. Pass nil to have
// setMigrateFillDelay create the connections itself using ignorablePodNames.
//
// When force is false the call is skipped when delay equals status.DynamicMigrateFillDelay,
// which tracks the last value AKO successfully applied and is persisted after every server call.
// Set force=true to bypass this guard; use it in safety-net / revert paths to protect against
// the rare case where the previous status patch failed and the shadow value is stale while the
// live cluster is still at the old override value.
// It is also needed when pods were created after the last call (rack revision change): they run
// with the configured value, not the recorded one.
func (r *SingleClusterReconciler) setMigrateFillDelay(
	ctx context.Context,
	policy *as.ClientPolicy,
	delay uint32,
	ignorablePodNames sets.Set[string],
	hostConns []*deployment.HostConn,
	force bool,
) common.ReconcileResult {
	if !force && delay == r.aeroCluster.Status.DynamicMigrateFillDelay {
		r.Log.Info("migrate-fill-delay already at desired value, skipping", "value", delay)
		return common.ReconcileSuccess()
	}

	// Use the caller-supplied connections when available; otherwise fetch the pod list now.
	// This doesn't make actual connection, only objects having connection info are created.
	allHostConns := hostConns
	if allHostConns == nil {
		var err error

		allHostConns, err = r.newAllHostConnWithOption(ctx, ignorablePodNames)
		if err != nil {
			return common.ReconcileError(fmt.Errorf("get host connections for cluster nodes: %w", err))
		}
	}

	r.Log.Info("Setting migrate-fill-delay", "migrateFillDelay", delay)

	if err := deployment.SetMigrateFillDelay(r.Log, policy, allHostConns, int(delay)); err != nil {
		return common.ReconcileError(err)
	}

	// Persist DynamicMigrateFillDelay immediately so the value survives a mid-reconcile requeue.
	// Use a separate patchTarget (same pattern as conditions.go) so the API server's full
	// response is NOT written back into r.aeroCluster — which would silently overwrite any
	// spec fields that the user changed mid-reconcile. Only the changed status field and the
	// new ResourceVersion are selectively copied back.
	patchTarget := r.aeroCluster.DeepCopy()
	patch := client.MergeFrom(r.aeroCluster.DeepCopy())

	patchTarget.Status.DynamicMigrateFillDelay = delay

	if err := r.Client.Status().Patch(ctx, patchTarget, patch); err != nil {
		return common.ReconcileError(fmt.Errorf("persist dynamic migrate-fill-delay in status: %w", err))
	}

	r.aeroCluster.Status.DynamicMigrateFillDelay = patchTarget.Status.DynamicMigrateFillDelay
	r.aeroCluster.ResourceVersion = patchTarget.ResourceVersion

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) setDynamicConfig(
	ctx context.Context,
	dynamicConfDiffPerPod map[string]asconfig.DynamicConfigMap, pods []*corev1.Pod, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	// This doesn't make actual connection, only objects having connection info are created
	allHostConns, err := r.newAllHostConnWithOption(ctx, ignorablePodNames)
	if err != nil {
		return common.ReconcileError(
			fmt.Errorf(
				"get host connections for cluster nodes: %w", err,
			),
		)
	}

	podList := make([]corev1.Pod, 0, len(pods))
	podIPNameMap := make(map[string]string, len(pods))

	for idx := range pods {
		podIPNameMap[pods[idx].Status.PodIP] = pods[idx].Name
		podList = append(podList, *pods[idx])
	}

	selectedHostConns, err := r.newPodsHostConnWithOption(podList, ignorablePodNames)
	if err != nil {
		return common.ReconcileError(
			fmt.Errorf(
				"get host connections for cluster nodes: %w", err,
			),
		)
	}

	if len(selectedHostConns) == 0 {
		r.Log.Info("No Pods selected for dynamic config change")

		return common.ReconcileSuccess()
	}

	for _, host := range selectedHostConns {
		podName := podIPNameMap[host.ASConn.AerospikeHostName]

		asConfCmds, err := asconfig.CreateSetConfigCmdList(r.Log, dynamicConfDiffPerPod[podName],
			host.ASConn, r.getClientPolicy(ctx))
		if err != nil {
			// Assuming error returned here will not be a server error.
			return common.ReconcileError(err)
		}

		r.Log.Info("Generated dynamic config commands",
			"commands", asConfCmds, "pod", utils.NewNamespacedName(r.aeroCluster.Namespace, podName))

		if succeededCmds, err := deployment.SetConfigCommandsOnHosts(r.Log, r.getClientPolicy(ctx), allHostConns,
			[]*deployment.HostConn{host}, asConfCmds); err != nil {
			errorStatus := asdbv1.Failed

			// if the len of succeededCmds is not 0 along with error, then it is partially failed.
			if len(succeededCmds) != 0 {
				errorStatus = asdbv1.PartiallyFailed
			}

			// Counted before the status patch so that a failed patch does not lose the update attempt.
			r.incDynamicConfigUpdateMetric(dynamicConfigResultFromStatus(errorStatus))

			patches := make([]jsonpatch.PatchOperation, 0, 1)

			patch := jsonpatch.PatchOperation{
				Operation: patchOperationReplace,
				Path:      "/status/pods/" + podName + "/dynamicConfigUpdateStatus",
				Value:     errorStatus,
			}
			patches = append(patches, patch)

			if patchErr := r.patchPodStatus(
				ctx, patches,
			); patchErr != nil {
				return common.ReconcileError(
					errors.Join(
						fmt.Errorf("update status: %w", patchErr),
						fmt.Errorf("apply dynamic config: %w", err),
					),
				)
			}

			return common.ReconcileError(err)
		}

		if err := r.updateAerospikeConfInPod(podName); err != nil {
			return common.ReconcileError(err)
		}

		r.incDynamicConfigUpdateMetric(dynamicConfigResultSuccess)
	}

	return common.ReconcileSuccess()
}

// skipCheckpointCmdFmt opts one namespace out of the cluster-wide
// index-checkpoint-path. skip-checkpoint is the only dynamic index-checkpoint key.
const skipCheckpointCmdFmt = "set-config:context=namespace;namespace=%s;skip-checkpoint=true"

// checkpointParkTimeoutSec is the park the server holds after the save, waiting for AKO's SIGTERM
// Passed to CheckpointSave (1..3600 s; the server's own default is 300 s).
// The clock starts once the copy has finished. It only has to cover
// how long AKO takes to notice a finished checkpoint and delete the pod: the discharge
// phase polls 6 × 10 s and then requeues for 60 s, so the copy is seen within ~70 s of
// completing even in the worst alignment, and the delete follows in that same pass.
const checkpointParkTimeoutSec = 300

// triggerIndexCheckpointSave sends checkpoint-save to every pod in pods whose checkpoint the
// replacement pod could still read, then polls checkpoint-status for them together. Called
// once per batch, before any pod is touched.
// Idempotence comes from the server, the save is sent unconditionally, and the response classified,
// so a pod already saving, or fresh save, both resolve correctly with no additional state.
// Checkpointing is skipped for namespace if
// 1. Data-size is changes
// 2. Namespace is not in checkpointEnabledNSs
// 3. Namespace is removed or the checkpoint path is changed
func (r *SingleClusterReconciler) triggerIndexCheckpointSave(
	ctx context.Context,
	pods []*corev1.Pod, rackState *RackState,
) common.ReconcileResult {
	if len(pods) == 0 {
		return common.ReconcileSuccess()
	}

	policy := r.getClientPolicy(ctx)

	var anyParked bool

	// No checkpoint-status precheck: the server answers a re-issue idempotently so an already-saving pod
	// classifies as CheckpointSaveAccepted below
	for _, pod := range pods {
		// Read the aerospikeConfig from the annotation to understand the intermediate updates done during mid-reconcile.
		// Status is not reliable in this case because it doesn't tell about intermediate updates
		runningConf, err := runningAerospikeConfig(r.Log, pod)
		if err != nil {
			return common.ReconcileError(err)
		}

		if runningConf == nil {
			continue
		}

		eligibleNSs, skipNSs := r.splitCheckpointNamespaces(runningConf, rackState.Rack.AerospikeConfig.Value)
		if len(eligibleNSs) == 0 {
			if len(skipNSs) != 0 {
				r.Log.Info("Skipping index checkpoint save, no namespace's checkpoint would be read",
					"pod", utils.GetNamespacedName(pod), "skippedNamespaces", skipNSs)
			}

			continue
		}

		r.skipCheckpointForNamespaces(pod, skipNSs, policy)

		verdict, err := r.newAsConn(pod).CheckpointSave(policy, checkpointParkTimeoutSec)
		if err != nil {
			// Network-level failure (connection error, timeout, EOF).
			return common.ReconcileError(
				fmt.Errorf("checkpoint-save on Pod %s: %w", utils.GetNamespacedNameString(pod), err),
			)
		}

		switch verdict {
		case deployment.CheckpointSaveRejected:
			return common.ReconcileError(fmt.Errorf(
				"checkpoint-save rejected by Pod %s", utils.GetNamespacedNameString(pod)))

		case deployment.CheckpointSaveAccepted:
			// Running, finished, or failed — the discharge phase distinguishes them, and a
			// failed save gets its IndexCheckpointFailed event from there with the
			// namespace list.
			r.Log.Info("Index checkpoint save already accepted", "pod", utils.GetNamespacedName(pod))
			r.markPodCheckpointParked(ctx, pod)

			anyParked = true

		case deployment.CheckpointSaveNothingToDo:
			// The server disagrees with the config AKO derived its namespace set from.
			// Retrying cannot fix it, and no checkpoint was possible, so proceed rather
			// than wedge the restart.
			r.Log.Info("Server reports no checkpointing namespace, proceeding without a checkpoint",
				"pod", utils.GetNamespacedName(pod), "expectedNamespaces", eligibleNSs)

		case deployment.CheckpointSaveTriggered:
			r.Log.Info("Index checkpoint save triggered",
				"pod", utils.GetNamespacedName(pod), "namespaces", eligibleNSs,
				"parkTimeoutSeconds", checkpointParkTimeoutSec)
			r.markPodCheckpointParked(ctx, pod)

			anyParked = true
		}
	}

	// Requeue only when something actually checkpointing. Every pod answering NothingToDo means no
	// node is holding a checkpoint, so falling through lets the caller delete in this pass;
	// requeueing unconditionally would spin forever on a cluster whose running config never
	// resolves a checkpoint path.
	if anyParked {
		return common.ReconcileRequeueAfter(1)
	}

	return common.ReconcileSuccess()
}

// markPodCheckpointParked records on the pod that its Aerospike node is checkpointing, so later
// reconciles can tell it is out of the cluster without asking the server — which a parked node would refuse anyway.
// Written only after checkpoint-save has been accepted, so the annotation can never claim
// a park that did not happen. The reverse — a park with no annotation — is possible if the
// patch cannot be written at all, and degrades to the pre-annotation behaviour: the node is
// treated as a cluster member, so cluster info calls hit it and fail until its park times
// out and it restarts. Failing the reconcile here would fix neither, so it is retried, then
// reported as precisely as we can and left to self-heal.
func (r *SingleClusterReconciler) markPodCheckpointParked(ctx context.Context, pod *corev1.Pod) {
	containerID := utils.GetAerospikeServerContainerID(pod)
	// This condition is technically not reachable. The pod object used to trigger checkpoint-save is checked here, so
	// it'll have the containerID set
	if containerID == "" {
		r.Log.Info("No aerospike-server container ID, cannot record checkpoint park",
			"pod", utils.GetNamespacedName(pod))

		return
	}

	// Capture the base and set the annotation ONCE, before the retry — a base captured
	// inside a retry of an already-mutated pod diffs to an empty patch.
	patch := client.MergeFrom(pod.DeepCopy())

	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}

	pod.Annotations[asdbv1.IndexCheckpointParkedAnnotation] = containerID
	// Backoff config retires the annotation patch 5 times with defined backup-off factor
	if err := retry.OnError(wait.Backoff{
		Steps:    5,
		Duration: 1 * time.Second,
		Factor:   2,
		Jitter:   0.1,
	}, func(err error) bool { return !k8serrors.IsNotFound(err) },
		func() error {
			return r.Patch(ctx, pod, patch)
		}); err != nil {
		if k8serrors.IsNotFound(err) {
			r.Log.Info("Pod deleted before the checkpoint park could be recorded, nothing to track",
				"pod", utils.GetNamespacedName(pod))

			return
		}

		r.Log.Error(err, "Failed to record the index checkpoint park. This node has left the "+
			"cluster but AKO cannot tell, so cluster operations will fail until its park times "+
			"out and the container restarts",
			"pod", utils.GetNamespacedName(pod), "parkTimeoutSeconds", checkpointParkTimeoutSec)
	}
}

// splitCheckpointNamespaces divides the namespaces one pod's server is checkpointing into
// those still worth saving (eligibleNSs) and those to opt out (skipNSs). runningConf is that
// pod's running config, specConf the rack's desired one.
// A namespace is skipped when the replacement pod will never usably read its checkpoint:
//   - the cluster-wide path moved, so it lands at the abandoned path;
//   - the namespace stopped checkpointing in the spec (removed, skip-checkpoint,);
//   - its in-memory data layout changed — a different data-size, or storage backing
//     gained or lost, so the checkpoint no longer describes the layout the replacement pod will have.
func (r *SingleClusterReconciler) splitCheckpointNamespaces(
	runningConf, specConf map[string]interface{},
) (eligibleNSs, skipNSs []string) {
	runningNSs := asdbv1.GetIndexCheckpointNamespaces(runningConf)
	if len(runningNSs) == 0 {
		return nil, nil
	}

	// The path is cluster-wide, so a change to it invalidates every namespace's checkpoint
	// at once.
	if asdbv1.GetIndexCheckpointPath(runningConf) != asdbv1.GetIndexCheckpointPath(specConf) {
		r.Log.Info("Excluding every namespace from the imminent index checkpoint save: "+
			"the cluster-wide index-checkpoint-path moved, so every checkpoint would land "+
			"at the abandoned path", "namespaces", runningNSs)

		return nil, runningNSs
	}

	specNSs := sets.New[string](asdbv1.GetIndexCheckpointNamespaces(specConf)...)

	oldSizes := asdbv1.GetInMemoryNsDataSizes(runningConf)
	newSizes := asdbv1.GetInMemoryNsDataSizes(specConf)

	for _, ns := range runningNSs {
		oldSize := oldSizes[ns]
		newSize := newSizes[ns]

		switch {
		case !specNSs.Has(ns):
			r.Log.Info("Excluding namespace from the imminent index checkpoint save: it "+
				"stopped checkpointing (removed from the CR, skip-checkpoint set)", "namespace", ns)

			skipNSs = append(skipNSs, ns)

		case oldSize != newSize:
			// data-size changes make the checkpoint incompatible with the replacement pod, so skip it.
			// Moving from pure in-memory data to disk backing makes the checkpoint incompatible with the
			// replacement pod, so skip it.
			r.Log.Info("Excluding namespace from the imminent index checkpoint save: its "+
				"in-memory data layout changed, so the checkpoint save would be rejected",
				"namespace", ns, "oldDataSize", oldSize, "newDataSize", newSize)

			skipNSs = append(skipNSs, ns)

		default:
			eligibleNSs = append(eligibleNSs, ns)
		}
	}

	return eligibleNSs, skipNSs
}

// skipCheckpointForNamespaces opts each namespace out of the imminent save by
// setting skip-checkpoint dynamically on the pod. Must run BEFORE that pod's
// checkpoint-save — once the save fires, set-config is FORBIDDEN for the whole park.
// Failures are logged at Error but never fatal: a failed set-config leaves the
// namespace checkpointing, costing a redundant copy that stretches the park — worth
// an operator's attention, not an aborted restart.
func (r *SingleClusterReconciler) skipCheckpointForNamespaces(
	pod *corev1.Pod, skippedNSs []string, policy *as.ClientPolicy,
) {
	if len(skippedNSs) == 0 {
		return
	}

	asConn := r.newAsConn(pod)

	for _, ns := range skippedNSs {
		cmd := fmt.Sprintf(skipCheckpointCmdFmt, ns)

		resp, err := asConn.RunInfo(policy, cmd)
		if err != nil {
			r.Log.Error(err, "Could not set skip-checkpoint, namespace will be checkpointed needlessly",
				"pod", utils.GetNamespacedName(pod), "namespace", ns)

			continue
		}

		if respVal := resp[cmd]; info.IsInfoErrorResponse(respVal) {
			r.Log.Error(fmt.Errorf("skip-checkpoint rejected"),
				"Could not set skip-checkpoint, namespace will be checkpointed needlessly",
				"pod", utils.GetNamespacedName(pod), "namespace", ns, "response", respVal)

			continue
		}

		// Why the namespace was excluded is logged once by the caller; this line only
		// confirms the opt-out landed.
		r.Log.Info("Excluded namespace from the imminent index checkpoint save",
			"pod", utils.GetNamespacedName(pod), "namespace", ns)
	}
}

// pollAndDeleteParkedPods polls checkpoint-status across the parked pods and deletes each
// pod as its save completes, acting on the same response that proved it.
// Deleting per pod rather than after the whole batch so that skewed/slow sibling node doesn't slow the
// whole batch leading to park timeout and asd exit.
// Pods still copying stay pending; whatever remains at the window's end requeues. Deleted
// pods are returned even alongside an error, so the caller's bookkeeping never loses a
// delete that happened.
func (r *SingleClusterReconciler) pollAndDeleteParkedPods(
	ctx context.Context, pods []*corev1.Pod, rackForPod map[string]*RackState,
) (deleted []*corev1.Pod, res common.ReconcileResult) {
	const (
		maxRetry      = 6
		retryInterval = 10 * time.Second
	)

	policy := r.getClientPolicy(ctx)
	pending := make([]*corev1.Pod, len(pods))
	copy(pending, pods)

	for i := 0; i < maxRetry && len(pending) > 0; i++ {
		r.Log.V(1).Info("Waiting for index checkpoints to complete",
			"pods", getPodNames(pending), "attempt", i+1)

		time.Sleep(retryInterval)

		stillPending := make([]*corev1.Pod, 0, len(pending))

		for _, pod := range pending {
			resp, err := r.newAsConn(pod).CheckpointStatus(policy)

			switch {
			case errors.Is(err, deployment.ErrCheckpointNotConfigured):
				// The running server resolves no checkpoint path at all — its config
				// disagrees with the rack status AKO derived its namespace set from.
				// Retrying cannot change that, and there is no park to discharge.
				r.Log.Info("Server reports index checkpoint is not configured, leaving Pod to the normal flow",
					"pod", utils.GetNamespacedName(pod))

				continue

			case err != nil:
				r.Log.Info("Server checkpoint-status unavailable, will retry",
					"pod", utils.GetNamespacedName(pod), "error", err)
				stillPending = append(stillPending, pod)

				continue

			case len(resp.Namespaces) == 0 && !resp.IsParked:
				// Nothing reported and not parked: either a restarted asd, or a node with
				// nothing to save that accepted the save but is still shutting down — it
				// answers is_parked=false until the park is entered. Do NOT clear the
				// annotation; it is what re-selects that second case until is_parked flips,
				// while a restarted asd drops out on its own when its container ID stops
				// matching. The PARKED form of an empty response falls through instead —
				// see checkpointDone.
				r.Log.Info("Server reports no checkpointing namespace and no park",
					"pod", utils.GetNamespacedName(pod))

				continue
			}

			done, failedNSs := checkpointDone(resp)
			if !done {
				r.Log.Info("Index checkpoint in progress", "pod", utils.GetNamespacedName(pod),
					"status", resp)

				stillPending = append(stillPending, pod)

				continue
			}

			if len(failedNSs) > 0 {
				r.Log.Info("Index checkpoint failed for one or more namespaces, falling back to cold restart",
					"pod", utils.GetNamespacedName(pod), "failedNamespaces", failedNSs, "status", resp)
				r.Recorder.Eventf(
					r.aeroCluster, corev1.EventTypeWarning, "IndexCheckpointFailed",
					"[rack-%d] Index checkpoint failed for Pod %s namespaces %s; proceeding with cold restart",
					rackForPod[pod.Name].Rack.ID, utils.GetNamespacedNameString(pod),
					strings.Join(failedNSs, ", "),
				)
			}

			// The namespaces that reached done; a partial failure is reported separately above.
			savedNSs := sets.List(sets.KeySet(resp.Namespaces).Difference(sets.New(failedNSs...)))

			// Logged before the delete so the completion is recorded even if the delete fails.
			r.Log.Info("Index checkpoint completed", "pod", utils.GetNamespacedName(pod),
				"namespaces", savedNSs, "status", resp)

			// isFailureRecovery is false by construction: the checkpoint save is only
			// triggered on the planned path, so a parked pod is never a failure-recovery pod.
			if err := r.deletePodWithLocalPVCs(ctx, rackForPod[pod.Name], pod, false); err != nil {
				return deleted, common.ReconcileError(err)
			}

			r.incPodRestartMetric(podRestart, triggerPlanned)

			deleted = append(deleted, pod)

			r.Recorder.Eventf(
				r.aeroCluster, corev1.EventTypeNormal, "IndexCheckpointCompleted",
				"[rack-%d] Index checkpoint completed for Pod %s namespaces %s; restarting",
				rackForPod[pod.Name].Rack.ID, utils.GetNamespacedNameString(pod),
				strings.Join(savedNSs, ", "),
			)
		}

		pending = stillPending
	}

	if len(pending) > 0 {
		r.Log.Info("Index checkpoint not done within polling window, requeueing reconcile",
			"pods", getPodNames(pending))

		return deleted, common.ReconcileRequeueAfter(10)
	}

	return deleted, common.ReconcileSuccess()
}

// checkpointDone reports whether this pod's checkpoint has finished and which namespaces failed.
// failedNSs lists reported namespaces in state=failed, so the caller can warn before proceeding with a cold restart.
// A parked node reporting NO namespaces is done: a node whose namespaces have all opted
// out parks without writing anything, so there is nothing to wait for and it still has to
// be deleted — it has left the cluster and cannot serve again. The caller screens out the
// empty-and-not-parked response, which is a restarted asd rather than a finished save.
func checkpointDone(
	resp deployment.CheckpointResponse,
) (done bool, failedNSs []string) {
	// Collected into a set so the returned order is stable.
	failed := sets.New[string]()

	for ns, status := range resp.Namespaces {
		if !status.IsTerminal() {
			return false, nil
		}

		if status.State == deployment.CheckpointStateFailed {
			failed.Insert(ns)
		}
	}

	return true, sets.List(failed)
}
