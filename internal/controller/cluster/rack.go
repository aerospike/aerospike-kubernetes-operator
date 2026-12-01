package cluster

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ls "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	lib "github.com/aerospike/aerospike-management-lib"
	"github.com/aerospike/aerospike-management-lib/asconfig"
)

type rackWithSTS struct {
	rackSTS   *appsv1.StatefulSet
	rackState *RackState
}

type revisionChangedRack struct {
	oldRack *RackState
	newRack *RackState
}

func (r *SingleClusterReconciler) reconcileRacks(ctx context.Context) common.ReconcileResult {
	r.Log.Info("Reconciling rack for AerospikeCluster")

	var (
		scaledDownRacks []rackWithSTS
		res             common.ReconcileResult
	)

	configuredRacks, revisionChangedRacks, racksToDelete, err := r.categoriseRacks(ctx)
	if err != nil {
		return common.ReconcileError(err)
	}

	// Store the ids of all revision changed racks
	r.computedState.revisionChangedRackIDs = sets.KeySet(revisionChangedRacks)

	ignorablePodNames, err := r.getIgnorablePods(ctx, racksToDelete, configuredRacks)
	if err != nil {
		return common.ReconcileError(err)
	}

	r.Log.Info(
		"Rack changes", "revisionChangedRacks", revisionChangedRacks, "racksToDelete",
		racksToDelete, "ignorablePods", ignorablePodNames.UnsortedList(),
	)

	// Finish any index-checkpointing pod before touching a rack, so nothing below has to cope
	// with a node that has left the cluster.
	if res = r.reconcileCheckpointingPods(
		ctx, allRackStates(configuredRacks, revisionChangedRacks, racksToDelete),
	); !res.IsSuccess {
		return res
	}

	// Handle failed pods for each configured rack. For revision-changed racks,
	// handleFailedPodsInRack only inspects new-revision STS pods — old-revision
	// STS pods are invisible to it. Check them explicitly before proceeding.
	if res = r.handleFailedPodsForAllRacks(ctx, configuredRacks, revisionChangedRacks, ignorablePodNames); !res.IsSuccess {
		return res
	}

	// All racks either passed handleFailedPodsInRack or had their old-revision
	// pods verified as healthy. Restore InProgress so the rest of the reconcile
	// loop can proceed.
	inProgress := asdbv1.AerospikeClusterInProgress

	if err = r.mergePatchStatus(
		ctx, &inProgress,
		metav1.Condition{
			Type:    string(asdbv1.AerospikeClusterConditionReady),
			Status:  metav1.ConditionFalse,
			Reason:  asdbv1.AerospikeClusterReasonReconciling,
			Message: "Reconcile in progress",
		},
	); err != nil {
		return common.ReconcileError(fmt.Errorf("mark reconcile in progress: %w", err))
	}

	// Classification pass: sort racks into scaled-down vs non-scaled-down lists
	// without calling reconcileRack yet. When the batch-quiesce feature is
	// enabled, reconcileQuiesceUndo runs before any reconcileRack call so that
	// pods quiesced by a prior pre-pass are restored to full membership before
	// rolling restarts or config updates execute on them.
	var nonScaledDownRacks []rackWithSTS

	// Finish every rack revision change before any other rack is touched.
	if res = r.reconcileRevisionChanges(ctx, configuredRacks, revisionChangedRacks, ignorablePodNames); !res.IsSuccess {
		return res
	}

	for idx := range configuredRacks {
		state := &configuredRacks[idx]

		if _, ok := revisionChangedRacks[state.Rack.ID]; ok {
			continue
		}

		found := &appsv1.StatefulSet{}
		stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
			utils.GetRackIdentifier(state.Rack.ID, state.Rack.Revision))

		if err = r.Get(ctx, stsName, found); err != nil {
			if !k8serrors.IsNotFound(err) {
				return common.ReconcileError(err)
			}

			// Create statefulset with 0 size rack and then scaleUp later in Reconcile
			zeroSizedRack := &RackState{Rack: state.Rack, Size: 0}

			found, res = r.createEmptyRack(ctx, zeroSizedRack)
			if !res.IsSuccess {
				return res
			}
		}

		if *found.Spec.Replicas > state.Size {
			scaledDownRacks = append(scaledDownRacks, rackWithSTS{rackSTS: found, rackState: state})
		} else {
			nonScaledDownRacks = append(nonScaledDownRacks, rackWithSTS{rackSTS: found, rackState: state})
		}
	}

	// Cross-rack parallel quiesce pre-pass (opt-in via EnableParallelScaleDownAcrossRacks).
	// The webhook prevents disabling the flag mid-scale-down, so a disabled flag
	// can never leave stale QuiesceAnnotation pods requiring cleanup.
	parallelScaleDownEnabled := ptr.Deref(r.aeroCluster.Spec.RackConfig.EnableParallelScaleDownAcrossRacks, false)

	var allTargets []*corev1.Pod

	if parallelScaleDownEnabled {
		// Collect scale-down candidates and undo any stale quiesces from a prior
		// (possibly reverted) scale-down before non-scaled-down racks are reconciled.
		if allTargets, res = r.buildScaleDownTargets(ctx, scaledDownRacks, racksToDelete); !res.IsSuccess {
			return res
		}

		if res = r.reconcileQuiesceUndo(ctx, allTargets, ignorablePodNames); !res.IsSuccess {
			return res
		}
	}

	// Reconcile non-scaled-down racks (always, regardless of flag).
	for idx := range nonScaledDownRacks {
		rack := &nonScaledDownRacks[idx]
		if res = r.reconcileRack(ctx, rack.rackSTS, rack.rackState, ignorablePodNames, nil); !res.IsSuccess {
			return res
		}
	}

	if parallelScaleDownEnabled {
		// Quiesce all scale-down candidates at once — single concurrent migration round.
		if res = r.reconcileParallelScaleDownQuiesce(ctx, allTargets, ignorablePodNames); !res.IsSuccess {
			return res
		}
	}

	// Reconcile scaled-down racks.
	for idx := range scaledDownRacks {
		state := scaledDownRacks[idx].rackState
		sts := scaledDownRacks[idx].rackSTS

		if res = r.reconcileRack(ctx, sts, state, ignorablePodNames, nil); !res.IsSuccess {
			return res
		}
	}

	if len(r.aeroCluster.Status.RackConfig.Racks) != 0 {
		// Delete racks removed from the cluster spec (scale down, delete STS/ConfigMap, cleanup dangling resources).
		if res = r.deleteRacks(ctx, racksToDelete, ignorablePodNames); !res.IsSuccess {
			if res.Err != nil {
				res.Err = fmt.Errorf("delete removed racks: %w", res.Err)
			}

			return res
		}
	}

	// Wait for pods across all racks to get ready before completing
	// reconcile for the racks. The STS may be correctly updated but the pods
	// might not be ready if they are running long-running init scripts or
	// aerospike index load.
	return r.waitForAllRacksReady(ctx, configuredRacks, ignorablePodNames)
}

// handleFailedPodsForAllRacks iterates every configured rack and ensures failed
// pods are handled before the main reconcile loop begins. For revision-changed
// racks, old-revision STS pods are invisible to handleFailedPodsInRack, so
// they are checked explicitly via checkRackPodsHealthy first.
func (r *SingleClusterReconciler) handleFailedPodsForAllRacks(
	ctx context.Context,
	configuredRacks []RackState,
	revisionChangedRacks map[int]revisionChangedRack,
	ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	for idx := range configuredRacks {
		state := &configuredRacks[idx]

		if rackInfo, ok := revisionChangedRacks[state.Rack.ID]; ok {
			oldRack := rackInfo.oldRack
			if res := r.checkRackPodsHealthy(ctx, oldRack.Rack.ID, oldRack.Rack.Revision, ignorablePodNames); !res.IsSuccess {
				return res
			}
		}

		found := &appsv1.StatefulSet{}
		stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
			utils.GetRackIdentifier(state.Rack.ID, state.Rack.Revision))

		if err := r.Get(ctx, stsName, found); err != nil {
			if !k8serrors.IsNotFound(err) {
				return common.ReconcileError(err)
			}

			continue
		}

		// Two-pass: reconcile then restart if not recovered.
		if res := r.handleFailedPodsInRack(ctx, found, state, ignorablePodNames); !res.IsSuccess {
			return res
		}
	}

	return common.ReconcileSuccess()
}

// waitForAllRacksReady waits for every configured rack's StatefulSet pods to
// become ready. When IgnoreSidecarFailure is set on an existing cluster only
// the Aerospike server container readiness is checked; otherwise all containers
// must be ready. Pods in ignorablePodNames are skipped in both cases.
func (r *SingleClusterReconciler) waitForAllRacksReady(
	ctx context.Context, configuredRacks []RackState, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	for idx := range configuredRacks {
		state := &configuredRacks[idx]
		found := &appsv1.StatefulSet{}
		stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
			utils.GetRackIdentifier(state.Rack.ID, state.Rack.Revision))

		if err := r.Get(ctx, stsName, found); err != nil {
			if !k8serrors.IsNotFound(err) {
				return common.ReconcileError(err)
			}

			// Create statefulset with 0 size rack and then scaleUp later in Reconcile
			zeroSizedRack := &RackState{Rack: state.Rack, Size: 0}

			var res common.ReconcileResult

			found, res = r.createEmptyRack(ctx, zeroSizedRack)

			if !res.IsSuccess {
				return res
			}
		}

		// When IgnoreSidecarFailure is set AND this is an existing cluster (status
		// already populated), only the Aerospike server container is verified —
		// sidecar failures are tolerated for existing pods.
		// On a fresh cluster deploy (IsStatusEmpty) we always require all containers
		// to be ready so that a permanently crashing sidecar is never silently
		// skipped and the cluster never incorrectly reaches Completed.
		// Pods in ignorablePodNames (server-failed) are skipped entirely in both cases.
		ignoreSidecar := asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure) && !r.IsStatusEmpty()

		var waitErr error

		if ignoreSidecar {
			waitErr = r.waitForSTSPodsServerReady(ctx, found, ignorablePodNames)
		} else {
			waitErr = r.waitForSTSToBeReady(ctx, found, ignorablePodNames)
		}

		if waitErr != nil {
			if errors.Is(waitErr, common.ErrStatefulSetNotReady) {
				// Pod is still starting up — genuine timeout, requeue and check again.
				// The wait is required in cases where scale up waits for a pod to
				// terminate times out and event is re-queued.
				// Next reconcile will not invoke scale up or down and will
				// fall through,
				// and might run reconcile steps common to all racks before the racks
				// have scaled up.
				waitMsg := "Timed out waiting for StatefulSet to be ready, will requeue"
				if ignoreSidecar {
					waitMsg = "Timed out waiting for Aerospike server containers to be ready, will requeue"
				}

				r.Log.Error(waitErr, waitMsg, "statefulSet", utils.GetNamespacedName(found))

				return common.ReconcileRequeueAfter(1)
			}

			return common.ReconcileError(waitErr)
		}
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) createEmptyRack(ctx context.Context, rackState *RackState) (
	*appsv1.StatefulSet, common.ReconcileResult,
) {
	r.Log.Info("Create new AerospikeCluster rack if needed")

	// NoOp if already exist
	r.Log.V(1).Info("AerospikeCluster", "spec", r.aeroCluster.Spec)

	// Bad config should not come here. It should be validated in validation hook
	cmName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
		utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision))
	if err := r.createSTSConfigMap(ctx, cmName, rackState.Rack); err != nil {
		return nil, common.ReconcileError(fmt.Errorf("create ConfigMap %s for rack %d: %w",
			utils.NamespacedName(cmName.Namespace, cmName.Name), rackState.Rack.ID, err))
	}

	stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
		utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision))

	found, err := r.createSTS(ctx, stsName, rackState)
	if err != nil {
		// Delete statefulset and everything related so that it can be properly created and updated in next run
		if found != nil {
			r.Log.V(1).Info(
				"StatefulSet setup failed. Deleting StatefulSet", "name",
				stsName,
			)
			_ = r.deleteSTS(ctx, found)
		}

		return nil, common.ReconcileError(fmt.Errorf("create StatefulSet %s for rack %d: %w",
			utils.NamespacedName(stsName.Namespace, stsName.Name), rackState.Rack.ID, err))
	}

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "RackCreated",
		"[rack-%d] Created rack", rackState.Rack.ID,
	)

	return found, common.ReconcileSuccess()
}

// getRacksToBeBlockedFromRoster identifies racks that should have their nodes blocked from roster
// and returns a slice of racks that have ForceBlockFromRoster: true
func getRacksToBeBlockedFromRoster(log logger, rackStateList []RackState) []asdbv1.Rack {
	var racksToBlock []asdbv1.Rack

	for _, rackState := range rackStateList {
		// Check if this rack has ForceBlockFromRoster set to true
		if asdbv1.GetBool(rackState.Rack.ForceBlockFromRoster) {
			racksToBlock = append(racksToBlock, *rackState.Rack)
			log.Info("Rack marked for roster blocking",
				"rackID", rackState.Rack.ID)
		}
	}

	return racksToBlock
}

func (r *SingleClusterReconciler) getRacksToDelete(ctx context.Context, rackStateList []RackState) (
	[]asdbv1.Rack, error,
) {
	oldRacks, err := r.getCurrentRackList(ctx)
	if err != nil {
		return nil, err
	}

	var toDelete []asdbv1.Rack

	for oldRackIdx := range oldRacks {
		var rackFound bool

		for rackStateIdx := range rackStateList {
			if oldRacks[oldRackIdx].ID == rackStateList[rackStateIdx].Rack.ID {
				rackFound = true
				break
			}
		}

		if !rackFound {
			toDelete = append(toDelete, oldRacks[oldRackIdx])
		}
	}

	return toDelete, nil
}

func (r *SingleClusterReconciler) deleteRacks(
	ctx context.Context, racksToDelete []asdbv1.Rack, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	for idx := range racksToDelete {
		rack := &racksToDelete[idx]
		found := &appsv1.StatefulSet{}
		stsName := utils.GetNamespacedNameForSTSOrConfigMap(
			r.aeroCluster, utils.GetRackIdentifier(rack.ID, rack.Revision),
		)

		err := r.Get(ctx, stsName, found)
		if err != nil {
			// If not found, then go to the next
			if k8serrors.IsNotFound(err) {
				continue
			}

			return common.ReconcileError(err)
		}

		// TODO: Add option for quick delete of rack. DefaultRackID should always be removed gracefully
		rackState := &RackState{Size: 0, Rack: rack}

		found, res := r.scaleDownRack(ctx, found, rackState, ignorablePodNames, nil)
		if !res.IsSuccess {
			return res
		}

		// Delete sts
		if err = r.deleteSTS(ctx, found); err != nil {
			r.Recorder.Eventf(
				r.aeroCluster, corev1.EventTypeWarning, "STSDeleteFailed",
				"[rack-%d] Failed to delete StatefulSet %s", rack.ID,
				utils.GetNamespacedNameString(found),
			)

			return common.ReconcileError(err)
		}

		// Delete configMap
		cmName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
			utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision))
		if err = r.deleteRackConfigMap(ctx, cmName); err != nil {
			return common.ReconcileError(err)
		}

		// Rack cleanup is done. Take time and cleanup dangling nodes and related resources that may not have been
		// cleaned up previously due to errors.
		if err = r.cleanupDanglingPodsRack(ctx, found, rackState); err != nil {
			return common.ReconcileError(err)
		}

		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeNormal, "RackDeleted",
			"[rack-%d] Deleted rack", rack.ID,
		)
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) upgradeOrRollingRestartRack(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState,
	ignorablePodNames sets.Set[string], podFailure *failedPodsInfo,
) (*appsv1.StatefulSet, common.ReconcileResult) {
	var (
		res            common.ReconcileResult
		podOpPerformed bool
	)
	// Always update configMap. We won't be able to find if a rack's config, and it's pod config is in sync or not
	// Checking rack.spec, rack.status will not work.
	// We may change config, let some pods restart with new config and then change config back to original value.
	// Now rack.spec, rack.status will be the same, but few pods will have changed config.
	// So a check based on spec and status will skip configMap update.
	// Hence, a rolling restart of pod will never bring pod to desired config
	if err := r.updateSTSConfigMap(
		ctx,
		utils.GetNamespacedNameForSTSOrConfigMap(
			r.aeroCluster, utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision),
		), rackState.Rack,
	); err != nil {
		return found, common.ReconcileError(fmt.Errorf("update ConfigMap for rack %d, StatefulSet %s: %w",
			rackState.Rack.ID, utils.GetNamespacedNameString(found), err))
	}

	// Handle enable security just after updating configMap.
	// This code will run only when security is being enabled in an existing cluster
	// Update for security is verified by checking the config hash of the pod with the
	// config hash present in config map
	if err := r.handleEnableSecurity(ctx, rackState, ignorablePodNames); err != nil {
		return found, common.ReconcileError(err)
	}

	// Upgrade
	upgradeNeeded, err := r.isRackUpgradeNeeded(ctx, rackState.Rack.ID, rackState.Rack.Revision, ignorablePodNames)
	if err != nil {
		return found, common.ReconcileError(err)
	}

	if upgradeNeeded {
		found, res = r.upgradeRack(ctx, found, rackState, ignorablePodNames, podFailure)
		if !res.IsSuccess {
			if res.Err != nil {
				r.Recorder.Eventf(
					r.aeroCluster, corev1.EventTypeWarning,
					"RackImageUpdateFailed",
					"[rack-%d] Failed to update image for StatefulSet %s",
					rackState.Rack.ID, utils.GetNamespacedNameString(found),
				)
				res.Err = fmt.Errorf("upgrade rack %d StatefulSet %s: %w",
					rackState.Rack.ID, utils.GetNamespacedNameString(found), res.Err)
			}

			return found, res
		}

		podOpPerformed = true
	} else {
		// Build the set of server-failed pod names. When isServerFailed=true the
		// caller has already classified every pod in the list as server-failed, so
		// we add them all without re-checking. When isServerFailed=false (sidecar-
		// failed), the server is running on all pods so the set stays empty —
		// dynamic config updates and asinfo calls remain enabled for those pods.
		serverFailedPodsNames := sets.New[string]()

		if podFailure != nil && podFailure.isServerFailed {
			for _, pod := range podFailure.pods {
				serverFailedPodsNames.Insert(pod.Name)
			}
		}

		rollingRestartInfo, err := r.getRollingRestartInfo(ctx, rackState, ignorablePodNames, serverFailedPodsNames)
		if err != nil {
			return found, common.ReconcileError(err)
		}

		if rollingRestartInfo.needRestart {
			// The exception to the rule that an operation function claims its own condition, as
			// scaleUpRack, scaleDownRack, and upgradeRack all do. rollingRestartRack cannot,
			// because it is also used as the recovery mechanism handleFailedPodsInRack to
			// force-restart a stuck pod. handleFailedPodsInRack should not be able to set this condition.
			if err := r.setConditions(ctx, metav1.Condition{
				Type:    string(asdbv1.AerospikeClusterConditionRollingRestart),
				Status:  metav1.ConditionTrue,
				Reason:  asdbv1.AerospikeClusterReasonRollingRestart,
				Message: fmt.Sprintf("Rolling restart rack %d", rackState.Rack.ID),
			}); err != nil {
				return found, common.ReconcileError(err)
			}

			found, res = r.rollingRestartRack(
				ctx, found, rackState, ignorablePodNames, rollingRestartInfo.restartTypeMap, podFailure,
			)
			if !res.IsSuccess {
				if res.Err != nil {
					r.Recorder.Eventf(
						r.aeroCluster, corev1.EventTypeWarning,
						"RackRollingRestartFailed",
						"[rack-%d] Failed to do rolling restart of StatefulSet %s",
						rackState.Rack.ID, utils.GetNamespacedNameString(found),
					)
					res.Err = fmt.Errorf("rolling restart rack %d StatefulSet %s: %w",
						rackState.Rack.ID, utils.GetNamespacedNameString(found), res.Err)
				}

				return found, res
			}

			podOpPerformed = true
		}

		if rollingRestartInfo.needUpdateConf {
			res = r.updateDynamicConfig(
				ctx, rackState, ignorablePodNames,
				rollingRestartInfo.restartTypeMap, rollingRestartInfo.dynamicConfDiffPerPod,
			)
			if !res.IsSuccess {
				if res.Err != nil {
					r.Recorder.Eventf(
						r.aeroCluster, corev1.EventTypeWarning,
						"RackDynamicConfigUpdateFailed",
						"[rack-%d] Failed to update dynamic config for StatefulSet %s",
						rackState.Rack.ID, utils.GetNamespacedNameString(found),
					)
					res.Err = fmt.Errorf("apply dynamic configuration update for rack %d StatefulSet %s: %w",
						rackState.Rack.ID, utils.GetNamespacedNameString(found), res.Err)
				}

				return found, res
			}

			podOpPerformed = true
		}
	}

	if r.aeroCluster.Spec.RackConfig.MaxIgnorablePods != nil {
		if res = r.handleNSOrDeviceRemovalForIgnorablePods(ctx, rackState, ignorablePodNames); !res.IsSuccess {
			return found, res
		}
	}

	// handle k8sNodeBlockList pods only if it is changed
	if !reflect.DeepEqual(r.aeroCluster.Spec.K8sNodeBlockList, r.aeroCluster.Status.K8sNodeBlockList) {
		found, res = r.handleK8sNodeBlockListPods(ctx, found, rackState, ignorablePodNames, podFailure)
		if !res.IsSuccess {
			return found, res
		}
	}

	// Guard scale-up when the reconcile is already handling failed pods and
	// either a pod-level operation (upgrade, rolling restart, dynamic config
	// update) was performed, or the rack is undergoing a revision migration.
	// In both cases, if any pod is still in a failed state, returning early
	// prevents the caller from adding more broken pods via scale-up.
	//
	// This check is intentionally skipped when podFailure is nil (no pre-known
	// failed pods) or when neither condition applies — for example, when a pod
	// fails due to an external reason and the user submits a pure scale-up.
	// In that case scale-up should not be blocked by the unrelated failure.
	if podFailure != nil && (podOpPerformed || r.computedState.revisionChangedRackIDs.Has(rackState.Rack.ID)) {
		if res := r.checkPodsFailedAfterRackOp(ctx, rackState, ignorablePodNames); !res.IsSuccess {
			return found, res
		}
	}

	return found, common.ReconcileSuccess()
}

// checkPodsFailedAfterRackOp fetches the current pod list for the rack and
// returns a non-success result if any non-ignorable pod is in a terminal
// failed state. This is called after an upgrade/rolling-restart to prevent
// scale-up from adding more broken pods to an already-degraded rack.
// IgnoreSidecarFailure is respected: when set, only the server container is
// checked; a crashing sidecar does not block scale-up.
func (r *SingleClusterReconciler) checkPodsFailedAfterRackOp(
	ctx context.Context, rackState *RackState, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	podList, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return common.ReconcileError(fmt.Errorf("list Pods for rack %d: %w", rackState.Rack.ID, err))
	}

	ignoreSidecar := asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure)

	for idx := range podList {
		pod := podList[idx]
		if ignorablePodNames.Has(pod.Name) {
			continue
		}

		var podState utils.PodState
		if ignoreSidecar {
			podState = utils.CheckServerFailedWithGrace(pod, false)
		} else {
			podState = utils.CheckPodFailedWithGrace(pod, false)
		}

		if podState.State == utils.PodFailed {
			// Return non-success with no error and no RequeueAfter. This
			// signals the caller to skip scale-up for this reconcile cycle
			// without triggering an error requeue on the failed-pod recovery
			// path.
			return common.ReconcileResult{IsSuccess: false}
		}
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) updateDynamicConfig(
	ctx context.Context, rackState *RackState,
	ignorablePodNames sets.Set[string], restartTypeMap map[string]RestartType,
	dynamicConfDiffPerPod map[string]asconfig.DynamicConfigMap,
) common.ReconcileResult {
	r.Log.Info("Update dynamic config in Aerospike Pods")

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "DynamicConfigUpdate",
		"[rack-%d] Started dynamic config update", rackState.Rack.ID,
	)

	var (
		err     error
		podList []*corev1.Pod
	)

	// List the pods for this aeroCluster's statefulset
	podList, err = r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return common.ReconcileError(fmt.Errorf(
			"list Pods for rack %d: %w",
			rackState.Rack.ID, err,
		))
	}

	// Find pods which needs restart
	podsToUpdate := make([]*corev1.Pod, 0, len(podList))

	for idx := range podList {
		pod := podList[idx]

		restartType := restartTypeMap[pod.Name]
		if restartType != noRestartUpdateConf {
			r.Log.Info("This Pod doesn't need any update, Skip this", "pod", utils.GetNamespacedName(pod))
			continue
		}

		podsToUpdate = append(podsToUpdate, pod)
	}

	if res := r.setDynamicConfig(ctx, dynamicConfDiffPerPod, podsToUpdate, ignorablePodNames); !res.IsSuccess {
		return res
	}

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "DynamicConfigUpdated",
		"[rack-%d] Finished dynamic config update", rackState.Rack.ID,
	)

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) handleNSOrDeviceRemovalForIgnorablePods(
	ctx context.Context, rackState *RackState, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	podList, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return common.ReconcileError(fmt.Errorf(
			"list Pods for rack %d: %w",
			rackState.Rack.ID, err,
		))
	}
	// Filter ignoredPods to update their dirtyVolumes in the status.
	// IgnoredPods are skipped from upgrade/rolling restart, and as a result in case of device removal, dirtyVolumes
	// are not updated in their pod status. This makes devices un-reusable as they cannot be cleaned up during init phase.
	// So, explicitly add dirtyVolumes for ignoredPods, so that they can be cleaned in the init phase.
	var ignoredPod []*corev1.Pod

	for idx := range podList {
		pod := podList[idx]
		// Pods, that are not in status are not even initialized, so no need to update dirtyVolumes.
		if _, ok := r.aeroCluster.Status.Pods[pod.Name]; ok {
			if ignorablePodNames.Has(pod.Name) {
				ignoredPod = append(ignoredPod, pod)
			}
		}
	}

	if len(ignoredPod) > 0 {
		if err := r.handleNSOrDeviceRemoval(ctx, rackState, ignoredPod); err != nil {
			return common.ReconcileError(err)
		}
	}

	return common.ReconcileSuccess()
}

// failedPodsInfo carries the set of pods that triggered a recovery reconcile
// and whether they are server-failed (server process down) or sidecar-failed
// (server running, sidecar crashing). The distinction controls one behaviour
// inside reconcileRack:
//   - serverFailedPodsNames set: populated from pods when isServerFailed=true,
//     left empty when isServerFailed=false so asinfo/dynamic-config paths are
//     not suppressed for sidecar-failed pods.
//
// Note: migrate-fill-delay revert for crashed pods is handled in
// handleFailedPodsInRack (before reconcileRack is called) and the reconciler
// safety net (reconciler.go), not inside reconcileRack itself.
type failedPodsInfo struct {
	pods           []*corev1.Pod
	isServerFailed bool
}

func (r *SingleClusterReconciler) reconcileRack(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState,
	ignorablePodNames sets.Set[string], podFailure *failedPodsInfo,
) common.ReconcileResult {
	r.Log.Info(
		"Reconcile existing Aerospike cluster StatefulSet", "statefulSet",
		utils.GetNamespacedName(found),
	)

	var res common.ReconcileResult

	r.Log.Info(
		"Ensure rack StatefulSet size is the same as the spec", "statefulSet",
		utils.GetNamespacedName(found),
	)

	desiredSize := rackState.Size
	currentSize := *found.Spec.Replicas

	// Scale down
	if currentSize > desiredSize {
		found, res = r.scaleDownRack(ctx, found, rackState, ignorablePodNames, nil)
		if !res.IsSuccess {
			if res.Err != nil {
				r.Recorder.Event(
					r.aeroCluster, corev1.EventTypeWarning,
					"RackScaleDownFailed",
					eventRackScaleFailureMessageWithCause(
						"scale down", rackState.Rack.ID,
						utils.GetNamespacedNameString(found), currentSize, desiredSize, res.Err,
					),
				)
				res.Err = fmt.Errorf(
					"scale down StatefulSet %s for rack %d (current %d, desired %d replicas): %w",
					utils.GetNamespacedNameString(found), rackState.Rack.ID, currentSize, desiredSize, res.Err,
				)
			}

			return res
		}
	}

	if err := r.updateAerospikeInitContainerImage(ctx, found); err != nil {
		return common.ReconcileError(fmt.Errorf("update init container image for StatefulSet %s: %w",
			utils.GetNamespacedNameString(found), err))
	}

	found, res = r.upgradeOrRollingRestartRack(ctx, found, rackState, ignorablePodNames, podFailure)
	if !res.IsSuccess {
		return res
	}

	// Scale up after upgrading, so that new pods come up with new image
	currentSize = *found.Spec.Replicas
	if currentSize < desiredSize {
		found, res = r.scaleUpRack(ctx, found, rackState)
		if !res.IsSuccess {
			if res.Err != nil {
				r.Recorder.Event(
					r.aeroCluster, corev1.EventTypeWarning, "RackScaleUpFailed",
					eventRackScaleFailureMessageWithCause(
						"scale up", rackState.Rack.ID,
						utils.GetNamespacedNameString(found), currentSize, desiredSize, res.Err,
					),
				)

				res.Err = fmt.Errorf(
					"scale up StatefulSet %s for rack %d (current %d, desired %d replicas): %w",
					utils.GetNamespacedNameString(found), rackState.Rack.ID, currentSize, desiredSize, res.Err,
				)
			}

			return res
		}
	}

	// All regular operations are complete. Take time and cleanup dangling nodes that have not been cleaned up
	// previously due to errors.
	if err := r.cleanupDanglingPodsRack(ctx, found, rackState); err != nil {
		return common.ReconcileError(err)
	}

	if err := r.reconcilePodService(ctx, rackState); err != nil {
		return common.ReconcileError(err)
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) scaleUpRack(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState,
) (
	*appsv1.StatefulSet, common.ReconcileResult,
) {
	desiredSize := rackState.Size

	oldSz := *found.Spec.Replicas

	r.Log.Info("Scaling up Pods", "currentSz", oldSz, "desiredSz", desiredSize)

	// Suppressed for a rack under revision migration: there the scale-up is one step of a
	// migration that also scales the old revision down, so claiming here would toggle ScalingUp
	// and ScalingDown once per batch as the two revisions trade Pods. The migration reports itself
	// as RackRevisionRollingOut for its whole duration, and its message carries the progress
	// towards the target size. This holds even when the rack is genuinely resized in the same pass
	if !r.computedState.revisionChangedRackIDs.Has(rackState.Rack.ID) {
		if err := r.setConditions(ctx, metav1.Condition{
			Type:    string(asdbv1.AerospikeClusterConditionScalingUp),
			Status:  metav1.ConditionTrue,
			Reason:  asdbv1.AerospikeClusterReasonScalingUp,
			Message: fmt.Sprintf("Scaling up rack %d", rackState.Rack.ID),
		}); err != nil {
			return found, common.ReconcileError(err)
		}
	}

	r.Recorder.Event(
		r.aeroCluster, corev1.EventTypeNormal, "RackScaleUp",
		eventRackScaleMessage(
			"Scaling up", rackState.Rack.ID,
			utils.GetNamespacedNameString(found), oldSz, desiredSize,
		),
	)

	podList, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return found, common.ReconcileError(fmt.Errorf(
			"list Pods for rack %d: %w",
			rackState.Rack.ID, err,
		))
	}

	var newPodNames []string
	for i := oldSz; i < desiredSize; i++ {
		newPodNames = append(newPodNames, getSTSPodName(found.Name, i))
	}

	// Ensure none of the to be launched pods are active.
	for _, newPodName := range newPodNames {
		for idx := range podList {
			if podList[idx].Name == newPodName {
				return found, common.ReconcileError(
					fmt.Errorf(
						"pending Pod %s: yet to be launched is still present",
						utils.NamespacedName(r.aeroCluster.Namespace, newPodName),
					),
				)
			}
		}
	}

	if err = r.cleanupDanglingPodsRack(ctx, found, rackState); err != nil {
		return found, common.ReconcileError(
			fmt.Errorf(
				"run scale-up pre-check for rack %d: %w",
				rackState.Rack.ID, err,
			),
		)
	}

	// Create pod service for the scaled up pod when node network is used in network policy
	if err = r.createOrUpdatePodServiceIfNeeded(ctx, newPodNames); err != nil {
		return nil, common.ReconcileError(err)
	}

	// Scale up the statefulset. Re-fetch the STS inside a RetryOnConflict
	// loop so that a stale resourceVersion (e.g. from a status update made by
	// the Kubernetes StatefulSet controller between our last Get and this
	// Update) does not cause a permanent conflict error. The replica count is
	// set inside the closure so each retry operates on the latest object.
	if err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, getStsErr := r.getSTS(ctx, rackState)
		if getStsErr != nil {
			return getStsErr
		}

		current.Spec.Replicas = &desiredSize
		found = current

		return r.Update(ctx, current, common.UpdateOption)
	}); err != nil {
		return found, common.ReconcileError(err)
	}

	// return a fresh copy
	found, err = r.getSTS(ctx, rackState)
	if err != nil {
		return found, common.ReconcileError(err)
	}

	r.Recorder.Event(
		r.aeroCluster, corev1.EventTypeNormal, "RackScaledUp",
		eventRackScaleMessage(
			"Scaled up", rackState.Rack.ID,
			utils.GetNamespacedNameString(found), oldSz, *found.Spec.Replicas,
		),
	)

	return found, common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) upgradeRack(
	ctx context.Context, statefulSet *appsv1.StatefulSet, rackState *RackState,
	ignorablePodNames sets.Set[string], podFailure *failedPodsInfo,
) (*appsv1.StatefulSet, common.ReconcileResult) {
	var (
		err     error
		podList []*corev1.Pod
	)

	if err = r.setConditions(ctx, metav1.Condition{
		Type:    string(asdbv1.AerospikeClusterConditionUpgrading),
		Status:  metav1.ConditionTrue,
		Reason:  asdbv1.AerospikeClusterReasonUpgrading,
		Message: fmt.Sprintf("Upgrading rack %d", rackState.Rack.ID),
	}); err != nil {
		return statefulSet, common.ReconcileError(err)
	}

	if podFailure != nil && len(podFailure.pods) != 0 {
		podList = podFailure.pods
	} else {
		// List the pods for this aeroCluster's statefulset
		podList, err = r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
		if err != nil {
			return statefulSet, common.ReconcileError(
				fmt.Errorf(
					"list Pods for rack %d: %w",
					rackState.Rack.ID, err,
				),
			)
		}
	}

	// Update STS definition. The operation is idempotent, so it's ok to call
	// it without checking for a change in the spec.
	//
	// Update strategy for statefulSet is OnDelete, so client.Update will not start update.
	// Update will happen only when a pod is deleted.
	// So first update image in STS and then delete a pod.
	// Pod will come up with new image.
	// Repeat the above process.
	err = r.updateSTS(ctx, statefulSet, rackState)
	if err != nil {
		return statefulSet, common.ReconcileError(
			fmt.Errorf("update StatefulSet spec for rack %d: %w",
				rackState.Rack.ID, err),
		)
	}

	// Find pods which need to be updated
	podsToUpgrade := make([]*corev1.Pod, 0, len(podList))

	for idx := range podList {
		pod := podList[idx]
		r.Log.Info("Check if Pod needs upgrade or not", "pod", utils.GetNamespacedName(pod))

		if ignorablePodNames.Has(pod.Name) {
			r.Log.Info("Pod found in ignore Pod list, skipping", "pod", utils.GetNamespacedName(pod))
			continue
		}

		if r.isPodOnDesiredImage(pod, false) {
			r.Log.Info("Pod doesn't need upgrade", "pod", utils.GetNamespacedName(pod))
			continue
		}

		podsToUpgrade = append(podsToUpgrade, pod)
	}

	podsBatchList := getPodsBatchList(
		r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize, podsToUpgrade, len(podList),
	)

	if len(podsBatchList) > 0 {
		// Handle one batch
		podsBatch := podsBatchList[0]

		r.Log.Info(
			"Calculated batch for doing rolling upgrade",
			"rackPodList", getPodNames(podList),
			"rearrangedPods", getPodNames(podsToUpgrade),
			"podsBatch", getPodNames(podsBatch),
			"rollingUpdateBatchSize", r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize,
		)

		podNames := getPodNames(podsBatch)
		if err = r.createOrUpdatePodServiceIfNeeded(ctx, podNames); err != nil {
			return nil, common.ReconcileError(err)
		}

		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeNormal, "PodImageUpdate",
			"[rack-%d] Updating containers on Pods %s",
			rackState.Rack.ID, eventNamespacedNames(r.aeroCluster.Namespace, podNames),
		)

		res := r.safelyDeletePodsAndEnsureImageUpdated(ctx, rackState, podsBatch, ignorablePodNames)
		if !res.IsSuccess {
			return statefulSet, res
		}

		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeNormal, "PodImageUpdated",
			"[rack-%d] Updated containers on Pods %s",
			rackState.Rack.ID, eventNamespacedNames(r.aeroCluster.Namespace, podNames),
		)

		// Handle the next batch in subsequent Reconcile.
		if len(podsBatchList) > 1 {
			return statefulSet, common.ReconcileRequeueAfter(1)
		}
	}

	// If it was last batch then go ahead return a fresh copy
	statefulSet, err = r.getSTS(ctx, rackState)
	if err != nil {
		return statefulSet, common.ReconcileError(err)
	}

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "RackImageUpdated",
		"[rack-%d] Updated image for StatefulSet %s",
		rackState.Rack.ID, utils.GetNamespacedNameString(statefulSet),
	)

	return statefulSet, common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) scaleDownRack(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState,
	ignorablePodNames sets.Set[string], customBatchSize *intstr.IntOrString,
) (*appsv1.StatefulSet, common.ReconcileResult) {
	desiredSize := rackState.Size

	// Continue if scaleDown is not needed
	if *found.Spec.Replicas <= desiredSize {
		return found, common.ReconcileSuccess()
	}

	r.Log.Info(
		"ScaleDown AerospikeCluster StatefulSet", "desiredSize", desiredSize,
		"currentSize", *found.Spec.Replicas, "rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
	)

	// Suppressed for a rack under revision migration, for the reason given in scaleUpRack. This
	// also covers the deleteRacks call that drains the old revision's StatefulSet, since the set
	// is keyed by rack ID and so matches both revisions. A rack genuinely removed from the spec is
	// not in the set and still reports ScalingDown.
	if !r.computedState.revisionChangedRackIDs.Has(rackState.Rack.ID) {
		if err := r.setConditions(ctx, metav1.Condition{
			Type:    string(asdbv1.AerospikeClusterConditionScalingDown),
			Status:  metav1.ConditionTrue,
			Reason:  asdbv1.AerospikeClusterReasonScalingDown,
			Message: fmt.Sprintf("Scaling down rack %d", rackState.Rack.ID),
		}); err != nil {
			return found, common.ReconcileError(err)
		}
	}

	r.Recorder.Event(
		r.aeroCluster, corev1.EventTypeNormal, "RackScaleDown",
		eventRackScaleMessage(
			"Scaling down", rackState.Rack.ID,
			utils.GetNamespacedNameString(found), *found.Spec.Replicas, desiredSize,
		),
	)

	oldPodList, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return found, common.ReconcileError(fmt.Errorf(
			"list Pods for rack %d: %w",
			rackState.Rack.ID, err,
		))
	}

	// Code flow will reach this stage only when found.Spec.Replicas > desiredSize
	// Maintain a list of removed pods. It will be used for alumni-reset and tip-clear

	policy := r.getClientPolicy(ctx)
	diffPods := *found.Spec.Replicas - desiredSize

	// Use custom batch size if provided, otherwise use ScaleDownBatchSize
	batchSizeConfig := r.aeroCluster.Spec.RackConfig.ScaleDownBatchSize
	if customBatchSize != nil {
		batchSizeConfig = customBatchSize
	}

	podsBatchList := getPodsBatchList(
		batchSizeConfig, oldPodList[:diffPods], len(oldPodList),
	)

	// Handle one batch
	podsBatch := podsBatchList[0]

	r.Log.Info(
		"Calculated batch for Pod scale-down",
		"rackPodList", getPodNames(oldPodList),
		"podsBatch", getPodNames(podsBatch),
		"scaleDownBatchSize", batchSizeConfig,
	)

	var (
		runningPods             []*corev1.Pod
		isAnyPodRunningAndReady bool
	)

	for idx := range podsBatch {
		if utils.IsAerospikeServerReady(podsBatch[idx]) {
			// Server container is running (pod may still be sidecar-failing but
			// its Aerospike node is reachable — include in safe-stop/migration checks).
			runningPods = append(runningPods, podsBatch[idx])
			isAnyPodRunningAndReady = true

			continue
		}

		if ignorablePodNames.Has(podsBatch[idx].Name) {
			continue
		}

		// If the pod has no status entry in the CR it never completed initialization,
		// meaning Aerospike never started on it and it was never a cluster member.
		// It is safe to scale it down without migration safety checks.
		if _, hasStatus := r.aeroCluster.Status.Pods[podsBatch[idx].Name]; !hasStatus {
			r.Log.Info("Pod has no CR status entry; it never joined the cluster, proceeding with scale-down",
				"pod", podsBatch[idx].Name)

			ignorablePodNames.Insert(podsBatch[idx].Name)

			continue
		}

		// If the pod is not already in the ignorable set (i.e. not covered
		// by maxIgnorablePods), block the scale-down and wait for recovery.
		// Scaling down a failed pod skips migration safety checks and can delete
		// PVCs (cascadeDelete=true), causing data loss on any storage type.
		// The user can override this by raising maxIgnorablePods.
		return found, common.ReconcileError(
			fmt.Errorf(
				"status for Pod %s: not ready; waiting for recovery before scale-down to prevent data loss",
				podsBatch[idx].Name,
			),
		)
	}

	// Ignore safe stop check if all pods in the batch are not running.
	// Ignore migrate-fill-delay if pod is not running. Deleting this pod will not lead to any migration.
	if isAnyPodRunningAndReady {
		// migrateFillDelay=0: do not raise MFD before quiesce — for scale-down, fills should proceed
		// immediately once the node is permanently removed.
		// drainBeforeStability=true: always zero MFD first so any previously raised value is
		// cleared and fills can drain before the stability check.
		if res := r.waitForMultipleNodesSafeStopReady(ctx, runningPods, ignorablePodNames, 0, true); !res.IsSuccess {
			// The pod is running and is unsafe to terminate.
			return found, res
		}
	}

	// Wait for migration to complete before deleting the pods.
	if res := r.waitForMigrationToComplete(ctx, policy,
		ignorablePodNames,
	); !res.IsSuccess {
		if res.Err != nil {
			res.Err = fmt.Errorf("wait for migrations to complete before deleting Pods for rack %d: %w",
				rackState.Rack.ID, res.Err)
		}

		return found, res
	}

	// Scale down the StatefulSet. Re-fetch inside RetryOnConflict so a stale
	// resourceVersion (bumped by the Kubernetes StatefulSet controller) does not
	// cause a permanent conflict error.
	batchLen := utils.Len32(podsBatch)
	// Capture the target size before the retry loop. If getSTS fails inside
	// the closure, found is not updated, so *found.Spec.Replicas would be the
	// stale pre-scale-down count — scaleDownTargetSize avoids that.
	originalSize := *found.Spec.Replicas
	scaleDownTargetSize := originalSize - batchLen

	if err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, getStsErr := r.getSTS(ctx, rackState)
		if getStsErr != nil {
			return getStsErr
		}

		current.Spec.Replicas = &scaleDownTargetSize
		found = current

		return r.Update(ctx, current, common.UpdateOption)
	}); err != nil {
		return found, common.ReconcileError(
			fmt.Errorf(
				"scale StatefulSet %s to %d replicas: %w",
				utils.GetNamespacedNameString(found), scaleDownTargetSize, err,
			),
		)
	}

	// Consider these checks if any pod in the batch is running and ready.
	// If all the pods are not running then we can safely ignore these checks.
	// These checks will fail if there is any other pod in failed state outside the batch.
	if isAnyPodRunningAndReady {
		// Wait for pods to get terminated
		if err = r.waitForSTSPodsServerReady(ctx, found, ignorablePodNames); err != nil {
			r.Log.Error(err, "Failed to wait for Aerospike server containers to be ready, will requeue",
				"statefulSet", utils.GetNamespacedName(found))

			return found, common.ReconcileRequeueAfter(1)
		}

		// This check is added only in scale down but not in rolling restart.
		// If scale down leads to unavailable or dead partition then we should scale up the cluster,
		// This can be left to the user but if we would do it here on our own then we can reuse
		// objects like pvc and service. These objects would have been removed if scaleup is left for the user.
		// In case of rolling restart, no pod cleanup happens, therefore rolling config back is left to the user.
		if err = r.validateSCClusterState(ctx, policy, ignorablePodNames); err != nil {
			r.Log.Error(
				err, "Cluster validation failed, re-setting AerospikeCluster StatefulSet to previous size",
				"statefulSet", utils.GetNamespacedName(found),
			)

			// Roll back the replica count. Re-fetch inside RetryOnConflict for
			// the same reason as the primary scale-down above.
			// Capture rollback target before the loop: at this point found holds
			// the already-scaled-down STS. If getSTS fails inside the closure,
			// found is not updated and *found.Spec.Replicas would be the
			// scaled-down size, not the rollback target we want to log.
			rollbackTargetSize := *found.Spec.Replicas + batchLen

			if rollbackErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current, getStsErr := r.getSTS(ctx, rackState)
				if getStsErr != nil {
					return getStsErr
				}

				current.Spec.Replicas = &rollbackTargetSize
				found = current

				return r.Update(ctx, current, common.UpdateOption)
			}); rollbackErr != nil {
				return found, common.ReconcileError(
					fmt.Errorf(
						"scale StatefulSet %s to %d replicas: %w",
						utils.GetNamespacedNameString(found), rollbackTargetSize, rollbackErr,
					),
				)
			}

			if err = r.waitForSTSPodsServerReady(ctx, found, ignorablePodNames); err != nil {
				r.Log.Error(
					err, "Failed to wait for Aerospike server containers to be ready after reset, will requeue",
					"statefulSet", utils.GetNamespacedName(found),
				)
			}

			return found, common.ReconcileRequeueAfter(1)
		}
	}

	// Fetch new object
	nFound, err := r.getSTS(ctx, rackState)
	if err != nil {
		return found, common.ReconcileError(
			fmt.Errorf(
				"get StatefulSet for rack %d: %w",
				rackState.Rack.ID, err,
			),
		)
	}

	found = nFound

	podNames := getPodNames(podsBatch)

	if err := r.cleanupPods(ctx, podNames, rackState); err != nil {
		return nFound, common.ReconcileError(
			fmt.Errorf(
				"clean up Pods %s: %w",
				strings.Join(utils.NamespacedNames(r.aeroCluster.Namespace, podNames), ", "), err,
			),
		)
	}

	r.Log.Info("Pod Removed", "podNames", podNames)
	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "PodDeleted",
		"[rack-%d] Deleted Pods %s",
		rackState.Rack.ID, eventNamespacedNames(r.aeroCluster.Namespace, podNames),
	)

	r.Recorder.Event(
		r.aeroCluster, corev1.EventTypeNormal, "RackScaledDown",
		eventRackScaleMessage(
			"Scaled down", rackState.Rack.ID,
			utils.GetNamespacedNameString(found), originalSize, scaleDownTargetSize,
		),
	)

	return found, common.ReconcileRequeueAfter(1)
}

func (r *SingleClusterReconciler) rollingRestartRack(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState,
	ignorablePodNames sets.Set[string], restartTypeMap map[string]RestartType,
	podFailure *failedPodsInfo,
) (*appsv1.StatefulSet, common.ReconcileResult) {
	r.Log.Info("Rolling restart AerospikeCluster StatefulSet Pods", "statefulSet", utils.GetNamespacedName(found))

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "RackRollingRestart",
		"[rack-%d] Started rolling restart", rackState.Rack.ID,
	)

	var (
		err     error
		podList []*corev1.Pod
	)

	if podFailure != nil && len(podFailure.pods) != 0 {
		podList = podFailure.pods
	} else {
		// List the pods for this aeroCluster's statefulset
		podList, err = r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
		if err != nil {
			return found, common.ReconcileError(fmt.Errorf(
				"list Pods for rack %d: %w",
				rackState.Rack.ID, err,
			))
		}
	}

	err = r.updateSTS(ctx, found, rackState)
	if err != nil {
		return found, common.ReconcileError(
			fmt.Errorf("update StatefulSet during rolling restart: %w", err),
		)
	}

	r.Log.Info(
		"StatefulSet spec updated - doing rolling restart",
	)

	// Find pods which need restart
	podsToRestart := make([]*corev1.Pod, 0, len(podList))

	for idx := range podList {
		pod := podList[idx]

		if ignorablePodNames.Has(pod.Name) {
			r.Log.Info("Pod found in ignore Pod list, skipping", "pod", utils.GetNamespacedName(pod))
			continue
		}

		restartType := restartTypeMap[pod.Name]
		if restartType == noRestart || restartType == noRestartUpdateConf {
			r.Log.Info("This Pod doesn't need rolling restart, Skip this", "pod", utils.GetNamespacedName(pod))
			continue
		}

		podsToRestart = append(podsToRestart, pod)
	}

	var podsBatchList = getPodsBatchList(
		r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize, podsToRestart, len(podList),
	)

	// Restart batch of pods
	if len(podsBatchList) > 0 {
		// Handle one batch
		podsBatch := podsBatchList[0]

		r.Log.Info(
			"Calculated batch for doing rolling restart",
			"rackPodList", getPodNames(podList),
			"rearrangedPods", getPodNames(podsToRestart),
			"podsBatch", getPodNames(podsBatch),
			"rollingUpdateBatchSize", r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize,
		)

		podNames := getPodNames(podsBatch)
		if err = r.createOrUpdatePodServiceIfNeeded(ctx, podNames); err != nil {
			return nil, common.ReconcileError(err)
		}

		if res := r.rollingRestartPods(ctx, rackState, podsBatch, ignorablePodNames, restartTypeMap); !res.IsSuccess {
			return found, res
		}

		// Handle next batch in subsequent Reconcile.
		if len(podsBatchList) > 1 {
			return found, common.ReconcileRequeueAfter(1)
		}
	}
	// It's last batch, go ahead

	// Return a fresh copy
	found, err = r.getSTS(ctx, rackState)
	if err != nil {
		return found, common.ReconcileError(err)
	}

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "RackRollingRestarted",
		"[rack-%d] Finished rolling restart", rackState.Rack.ID,
	)

	return found, common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) handleK8sNodeBlockListPods(
	ctx context.Context, statefulSet *appsv1.StatefulSet, rackState *RackState,
	ignorablePodNames sets.Set[string], podFailure *failedPodsInfo,
) (*appsv1.StatefulSet, common.ReconcileResult) {
	if err := r.updateSTS(ctx, statefulSet, rackState); err != nil {
		return statefulSet, common.ReconcileError(
			fmt.Errorf("process k8s node block list: %w", err),
		)
	}

	var (
		podList []*corev1.Pod
		err     error
	)

	if podFailure != nil && len(podFailure.pods) != 0 {
		podList = podFailure.pods
	} else {
		// List the pods for this aeroCluster's statefulset
		podList, err = r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
		if err != nil {
			return statefulSet, common.ReconcileError(fmt.Errorf(
				"list Pods for rack %d: %w",
				rackState.Rack.ID, err,
			))
		}
	}

	blockedK8sNodes := sets.NewString(r.aeroCluster.Spec.K8sNodeBlockList...)

	var podsToRestart []*corev1.Pod

	restartTypeMap := make(map[string]RestartType)

	for idx := range podList {
		pod := podList[idx]

		if blockedK8sNodes.Has(pod.Spec.NodeName) {
			r.Log.Info(
				"Pod found in blocked nodes list, migrating to a different node",
				"pod", utils.GetNamespacedName(pod),
			)

			podsToRestart = append(podsToRestart, pod)

			restartTypeMap[pod.Name] = podRestart
		}
	}

	podsBatchList := getPodsBatchList(
		r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize, podsToRestart, len(podList),
	)

	// Restart batch of pods
	if len(podsBatchList) > 0 {
		// Handle one batch
		podsBatch := podsBatchList[0]

		r.Log.Info(
			"Calculated batch for Pod migration to different nodes",
			"rackPodList", getPodNames(podList),
			"rearrangedPods", getPodNames(podsToRestart),
			"podsBatch", getPodNames(podsBatch),
			"rollingUpdateBatchSize", r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize,
		)

		// K8sNodeBlockList is reported as a rolling restart because the Pods come back up with the
		// same names. It shares the generic RollingRestart reason: a blocked-node Pod is normally
		// claimed by getRollingRestartTypeMap and restarted on the rolling-restart path.
		// This code flow is only reachable for ignorable pods.
		if len(podsBatch) > 0 {
			if err := r.setConditions(ctx, metav1.Condition{
				Type:   string(asdbv1.AerospikeClusterConditionRollingRestart),
				Status: metav1.ConditionTrue,
				Reason: asdbv1.AerospikeClusterReasonRollingRestart,
				Message: truncateConditionMessage(fmt.Sprintf(
					"Restarting Pods %s of rack %d to move them off blocked Kubernetes nodes",
					strings.Join(getPodNames(podsBatch), ", "), rackState.Rack.ID,
				)),
			}); err != nil {
				return statefulSet, common.ReconcileError(err)
			}
		}

		if res := r.rollingRestartPods(ctx, rackState, podsBatch, ignorablePodNames, restartTypeMap); !res.IsSuccess {
			return statefulSet, res
		}

		// Handle next batch in subsequent Reconcile.
		if len(podsBatchList) > 1 {
			return statefulSet, common.ReconcileRequeueAfter(1)
		}
	}

	return statefulSet, common.ReconcileSuccess()
}

type rollingRestartInfo struct {
	restartTypeMap              map[string]RestartType
	dynamicConfDiffPerPod       map[string]asconfig.DynamicConfigMap
	needRestart, needUpdateConf bool
}

func (r *SingleClusterReconciler) getRollingRestartInfo(
	ctx context.Context, rackState *RackState, ignorablePodNames, serverFailedPodsNames sets.Set[string]) (
	info *rollingRestartInfo, err error,
) {
	restartTypeMap, dynamicConfDiffPerPod, err := r.getRollingRestartTypeMap(ctx, rackState,
		ignorablePodNames, serverFailedPodsNames)
	if err != nil {
		return nil, err
	}

	needRestart, needUpdateConf := false, false

	for _, restartType := range restartTypeMap {
		switch restartType {
		case noRestart:
			// Do nothing
		case noRestartUpdateConf:
			needUpdateConf = true
		case podRestart, quickRestart:
			needRestart = true
		}
	}

	// Dynamic config update issues live asinfo commands to a running Aerospike
	// server. If any server-failed pods are present their server process is not
	// reachable, so the asinfo calls would fail or hang. Suppress the
	// config-update path entirely and let the pod restart (which follows)
	// apply the new configuration fresh on startup.
	if serverFailedPodsNames.Len() > 0 {
		needUpdateConf = false
		dynamicConfDiffPerPod = nil
	}

	info = &rollingRestartInfo{
		needRestart:           needRestart,
		needUpdateConf:        needUpdateConf,
		restartTypeMap:        restartTypeMap,
		dynamicConfDiffPerPod: dynamicConfDiffPerPod,
	}

	return info, nil
}

func (r *SingleClusterReconciler) isRackUpgradeNeeded(
	ctx context.Context, rackID int, rackRevision string, ignorablePodNames sets.Set[string]) (
	bool, error,
) {
	podList, err := r.getRackPodList(ctx, rackID, rackRevision)
	if err != nil {
		return true, fmt.Errorf(
			"list Pods for rack %d: %w",
			rackID, err,
		)
	}

	for idx := range podList.Items {
		pod := &podList.Items[idx]

		if ignorablePodNames.Has(pod.Name) {
			continue
		}

		if !r.isPodOnDesiredImage(pod, true) {
			r.Log.Info("Pod needs upgrade/downgrade", "pod", utils.GetNamespacedName(pod))
			return true, nil
		}
	}

	return false, nil
}

func (r *SingleClusterReconciler) isRackStorageUpdatedInAeroCluster(
	rackState *RackState, pod *corev1.Pod,
) bool {
	volumes := rackState.Rack.Storage.Volumes
	workDir := asdbv1.GetWorkDirectory(rackState.Rack.AerospikeConfig)

	for idx := range volumes {
		volume := &volumes[idx]
		// Check for Updated volumeSource
		if r.isStorageVolumeSourceUpdated(volume, pod) {
			r.Log.Info(
				"Volume added or volume source updated in rack storage" +
					" - Pod needs rolling restart",
			)

			return true
		}

		// Check for Added/Updated volumeAttachments
		var containerAttachments []asdbv1.VolumeAttachment

		containerAttachments = append(containerAttachments, volume.Sidecars...)

		if volume.Aerospike != nil {
			// Workdir volume is always mounted as subPath volumes for smd and usr subPath.
			// So, we need to handle workdir volume mount separately here.
			// Add different subPath volume mounts for workdir volume for storage update check
			if volume.Aerospike.Path == workDir {
				containerAttachments = append(
					containerAttachments, getWorkDirSubPathVolumeMounts(volume.Aerospike.Path)...)
			} else {
				containerAttachment := asdbv1.VolumeAttachment{
					ContainerName: asdbv1.AerospikeServerContainerName,
					Path:          volume.Aerospike.Path,
				}

				// Mount options (ReadOnly, SubPath, SubPathExpr, MountPropagation...) are only applicable
				// for hostPath volumes in aerospike containers, so we only include them in that case
				if volume.Source.HostPath != nil {
					containerAttachment.AttachmentOptions = asdbv1.AttachmentOptions{
						MountOptions: volume.Aerospike.MountOptions,
					}
				}

				containerAttachments = append(containerAttachments, containerAttachment)
			}
		}

		if r.isVolumeAttachmentAddedOrUpdated(
			volume.Name, containerAttachments, pod.Spec.Containers, workDir,
		) ||
			r.isVolumeAttachmentAddedOrUpdated(
				volume.Name, volume.InitContainers, pod.Spec.InitContainers, workDir,
			) {
			r.Log.Info(
				"New volume or volume attachment added/updated in rack" +
					" storage - pod needs rolling restart",
			)

			return true
		}
	}

	// Check for removed volumeAttachments
	allConfiguredContainers := []string{asdbv1.AerospikeServerContainerName}

	for idx := range r.aeroCluster.Spec.PodSpec.Sidecars {
		allConfiguredContainers = append(allConfiguredContainers, r.aeroCluster.Spec.PodSpec.Sidecars[idx].Name)
	}

	// Collect user-defined init containers. The aerospike-init container is intentionally
	// excluded here so that isVolumeAttachmentRemoved never inspects its volume mounts —
	// those mounts are operator-managed and are not individually tracked in the storage spec.
	var allConfiguredInitContainers []string

	for idx := range r.aeroCluster.Spec.PodSpec.InitContainers {
		if r.aeroCluster.Spec.PodSpec.InitContainers[idx].Name != asdbv1.AerospikeInitContainerName {
			allConfiguredInitContainers = append(
				allConfiguredInitContainers, r.aeroCluster.Spec.PodSpec.InitContainers[idx].Name,
			)
		}
	}

	rackStatusVolumes := r.getRackStatusVolumes(rackState)

	if r.isVolumeAttachmentRemoved(
		volumes, rackStatusVolumes, allConfiguredContainers,
		pod.Spec.Containers, false,
	) ||
		r.isVolumeAttachmentRemoved(
			volumes, rackStatusVolumes, allConfiguredInitContainers,
			pod.Spec.InitContainers, true,
		) {
		r.Log.Info(
			"Volume or volume attachment removed from rack storage" +
				" - pod needs rolling restart",
		)

		return true
	}

	return false
}

func (r *SingleClusterReconciler) getRackStatusVolumes(rackState *RackState) []asdbv1.VolumeSpec {
	for idx := range r.aeroCluster.Status.RackConfig.Racks {
		rack := &r.aeroCluster.Status.RackConfig.Racks[idx]
		if rack.ID == rackState.Rack.ID {
			return rack.Storage.Volumes
		}
	}

	return nil
}

func (r *SingleClusterReconciler) isStorageVolumeSourceUpdated(volume *asdbv1.VolumeSpec, pod *corev1.Pod) bool {
	podVolume := getPodVolume(pod, volume.Name)
	if podVolume == nil {
		// Volume not found in pod.volumes. This is newly added volume.
		r.Log.Info(
			"New volume added in rack storage - Pod needs rolling" +
				" restart",
		)

		return true
	}

	volumeCopy := lib.DeepCopy(volume).(*asdbv1.VolumeSpec)

	if volumeCopy.Source.Secret != nil {
		setDefaultsSecretVolumeSource(volumeCopy.Source.Secret)
	}

	if volumeCopy.Source.ConfigMap != nil {
		setDefaultsConfigMapVolumeSource(volumeCopy.Source.ConfigMap)
	}

	if !reflect.DeepEqual(podVolume.Secret, volumeCopy.Source.Secret) {
		r.Log.Info(
			"Volume source updated", "oldVolumeSource",
			podVolume.VolumeSource, "newVolumeSource", volume.Source,
		)

		return true
	}

	if !reflect.DeepEqual(podVolume.ConfigMap, volumeCopy.Source.ConfigMap) {
		r.Log.Info(
			"Volume source updated", "oldVolumeSource",
			podVolume.VolumeSource, "newVolumeSource", volume.Source,
		)

		return true
	}

	if !reflect.DeepEqual(podVolume.EmptyDir, volumeCopy.Source.EmptyDir) {
		r.Log.Info(
			"Volume source updated", "oldVolumeSource",
			podVolume.VolumeSource, "newVolumeSource", volume.Source,
		)

		return true
	}

	return false
}

func (r *SingleClusterReconciler) isVolumeAttachmentAddedOrUpdated(
	volumeName string, volumeAttachments []asdbv1.VolumeAttachment,
	podContainers []corev1.Container, workDir string,
) bool {
	for _, attachment := range volumeAttachments {
		container := getContainer(podContainers, attachment.ContainerName)
		// Not possible, only valid containerName should be there in attachment
		if container == nil {
			continue
		}

		volumeDevice := getContainerVolumeDevice(
			container.VolumeDevices, volumeName,
		)

		if volumeDevice != nil {
			// Found, check for updated
			if getOriginalPath(volumeDevice.DevicePath) != attachment.Path {
				r.Log.Info(
					"Volume updated in rack storage", "old", volumeDevice,
					"new", attachment,
				)

				return true
			}

			continue
		}

		found := false

		for _, volumeMount := range container.VolumeMounts {
			if volumeMount.Name != volumeName {
				continue
			}

			// This is to support backward compatibility for workdir volume mounts which were mounted directly
			// on workdir path earlier. Now we are mounting smd and usr subPath of workdir volume.
			// This condition will be true only for older existing clusters.
			// No need to check the mount options for this case as this is only for backward compatibility.
			if (attachment.Path == filepath.Join(workDir, asdbv1.WorkDirSubPathSmd) ||
				attachment.Path == filepath.Join(workDir, asdbv1.WorkDirSubPathUsr)) &&
				volumeMount.MountPath == workDir {
				r.Log.Info(
					"workDir volume mount found with legacy style, will be updated in next rolling restart, skipping",
				)

				found = true

				break
			}

			if getOriginalPath(volumeMount.MountPath) == attachment.Path &&
				volumeMount.SubPath == attachment.SubPath {
				// Found a matching mount, check for other options
				if volumeMount.ReadOnly != asdbv1.GetBool(attachment.ReadOnly) ||
					volumeMount.SubPathExpr != attachment.SubPathExpr ||
					!reflect.DeepEqual(volumeMount.MountPropagation, attachment.MountPropagation) {
					r.Log.Info(
						"Volume updated in rack storage", "old", volumeMount, "new", attachment,
					)

					return true
				}

				found = true

				break
			}
		}

		// If not found, this attachment is new or changed
		if !found {
			r.Log.Info(
				"Volume added or updated in rack storage", "volume", volumeName,
				"containerName", container.Name, "attachmentPath", attachment.Path, "subPath", attachment.SubPath,
			)

			return true
		}
	}

	return false
}

func (r *SingleClusterReconciler) isVolumeAttachmentRemoved(
	volumes []asdbv1.VolumeSpec,
	rackStatusVolumes []asdbv1.VolumeSpec,
	configuredContainers []string, podContainers []corev1.Container,
	isInitContainers bool,
) bool {
	// TODO: Deal with injected volumes later.
	for idx := range podContainers {
		container := &podContainers[idx]

		// Skip containers not owned by the operator (injected sidecars, etc.).
		// Note: for init containers, aerospike-init is intentionally absent from
		// configuredContainers — its volume mounts are operator-managed and not
		// individually tracked in the storage spec.
		if !utils.ContainsString(configuredContainers, container.Name) {
			continue
		}

		for _, volumeDevice := range container.VolumeDevices {
			if volumeDevice.Name == confDirName ||
				volumeDevice.Name == initConfDirName {
				continue
			}

			if !r.isContainerVolumeInStorage(
				volumes, volumeDevice.Name, container.Name, isInitContainers,
			) {
				if !r.isContainerVolumeInStorageStatus(
					rackStatusVolumes, volumeDevice.Name,
				) {
					continue
				}

				r.Log.Info(
					"Volume for container."+
						"volumeDevice removed from rack storage",
					"containerVolumeDevice", volumeDevice.Name,
					"containerName", container.Name,
				)

				return true
			}
		}

		for _, volumeMount := range container.VolumeMounts {
			if volumeMount.Name == confDirName ||
				volumeMount.Name == initConfDirName ||
				volumeMount.MountPath == podServiceAccountMountPath {
				continue
			}

			if !r.isContainerVolumeInStorage(
				volumes, volumeMount.Name, container.Name, isInitContainers,
			) {
				if !r.isContainerVolumeInStorageStatus(
					rackStatusVolumes, volumeMount.Name,
				) {
					continue
				}

				r.Log.Info(
					"Volume for container."+
						"volumeMount removed from rack storage",
					"containerVolumeMount", volumeMount.Name, "containerName",
					container.Name,
				)

				return true
			}
		}
	}

	return false
}

func (r *SingleClusterReconciler) isContainerVolumeInStorage(
	volumes []asdbv1.VolumeSpec, containerVolumeName string,
	containerName string, isInitContainers bool,
) bool {
	volume := getStorageVolume(volumes, containerVolumeName)
	if volume == nil {
		// Volume may have been removed, we allow removal of all volumes (except pv type)
		r.Log.Info(
			"Volume not found in rack storage", "volumeName",
			containerVolumeName,
		)

		return false
	}

	if isInitContainers {
		if !isContainerNameInStorageVolumeAttachments(
			containerName, volume.InitContainers,
		) {
			return false
		}
	} else {
		if containerName == asdbv1.AerospikeServerContainerName {
			if volume.Aerospike == nil {
				return false
			}
		} else {
			if !isContainerNameInStorageVolumeAttachments(
				containerName, volume.Sidecars,
			) {
				return false
			}
		}
	}

	return true
}

func (r *SingleClusterReconciler) isContainerVolumeInStorageStatus(
	volumes []asdbv1.VolumeSpec, containerVolumeName string,
) bool {
	volume := getStorageVolume(volumes, containerVolumeName)
	if volume == nil {
		r.Log.Info(
			"Volume is added from external source", "volumeName",
			containerVolumeName,
		)

		return false
	}

	return true
}

func (r *SingleClusterReconciler) getRackPodList(ctx context.Context, rackID int, rackRevision string) (
	*corev1.PodList, error,
) {
	// List the pods for this aeroCluster's statefulset
	podList := &corev1.PodList{}
	listOps := &client.ListOptions{
		Namespace:     r.aeroCluster.Namespace,
		LabelSelector: utils.GetAerospikeClusterRackLabelSelector(r.aeroCluster.Name, rackID, rackRevision),
	}

	// TODO: Should we add check to get only non-terminating pod? What if it is rolling restart
	if err := r.List(ctx, podList, listOps); err != nil {
		return nil, err
	}

	return podList, nil
}

func (r *SingleClusterReconciler) getAllRevisionRackPodList(ctx context.Context, rackID int) (
	*corev1.PodList, error,
) {
	// List the pods for this aeroCluster's statefulset
	podList := &corev1.PodList{}
	listOps := &client.ListOptions{
		Namespace: r.aeroCluster.Namespace,
		LabelSelector: ls.SelectorFromSet(
			utils.LabelsForAerospikeClusterRack(r.aeroCluster.Name, rackID, "")),
	}

	if err := r.List(ctx, podList, listOps); err != nil {
		return nil, err
	}

	return podList, nil
}

func (r *SingleClusterReconciler) getRackPodNames(rackState *RackState) []string {
	rackIdentifier := utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision)
	stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
		rackIdentifier)
	podNames := make([]string, 0, rackState.Size)

	for i := int32(0); i < rackState.Size; i++ {
		podNames = append(podNames, getSTSPodName(stsName.Name, i))
	}

	return podNames
}

func (r *SingleClusterReconciler) getOrderedRackPodList(ctx context.Context, rackID int, rackRevision string) (
	[]*corev1.Pod, error,
) {
	podList, err := r.getRackPodList(ctx, rackID, rackRevision)
	if err != nil {
		return nil, err
	}

	sortedList := make([]*corev1.Pod, len(podList.Items))

	for idx := range podList.Items {
		indexStr := strings.Split(podList.Items[idx].Name, "-")
		// Index is last, [1] can be rackID
		indexInt, _ := strconv.Atoi(indexStr[len(indexStr)-1])

		if indexInt >= len(podList.Items) {
			// Happens if we do not get full list of pods due to a crash,
			return nil, fmt.Errorf("error get pod list for rack:%v, rackRevision:%v", rackID, rackRevision)
		}

		sortedList[(len(podList.Items)-1)-indexInt] = &podList.Items[idx]
	}

	return sortedList, nil
}

func (r *SingleClusterReconciler) getCurrentRackList(ctx context.Context) (
	[]asdbv1.Rack, error,
) {
	var rackList []asdbv1.Rack

	rackList = append(rackList, r.aeroCluster.Status.RackConfig.Racks...)

	// Create dummy rack structures for dangling racks that have stateful sets but were deleted later because rack
	// before status was updated.
	statefulSetList, err := r.getClusterSTSList(ctx)
	if err != nil {
		return nil, err
	}

	for stsIdx := range statefulSetList.Items {
		stsName := statefulSetList.Items[stsIdx].Name

		rackID, rackRevision, err := utils.GetRackIDAndRevisionFromSTSName(r.aeroCluster.Name, stsName)
		if err != nil {
			return nil, err
		}

		found := false

		racks := r.aeroCluster.Status.RackConfig.Racks
		for rackIdx := range racks {
			if racks[rackIdx].ID == rackID && racks[rackIdx].Revision == rackRevision {
				found = true
				break
			}
		}

		if !found {
			// Create a dummy rack config using globals.
			// TODO: Refactor and reuse code in mutate setting.
			dummyRack := asdbv1.Rack{
				ID:              rackID,
				Revision:        rackRevision,
				Storage:         r.aeroCluster.Spec.Storage,
				AerospikeConfig: *r.aeroCluster.Spec.AerospikeConfig,
			}

			rackList = append(rackList, dummyRack)
		}
	}

	return rackList, nil
}

func (r *SingleClusterReconciler) handleEnableSecurity(
	ctx context.Context, rackState *RackState, ignorablePodNames sets.Set[string]) error {
	if !r.enablingSecurity() {
		// No need to proceed if security is not to be enabling
		return nil
	}

	// Get pods where security-enabled config is applied
	securityEnabledPods, err := r.getPodsWithUpdatedConfigForRack(ctx, rackState)
	if err != nil {
		return err
	}

	if len(securityEnabledPods) == 0 {
		// No security-enabled pods found
		return nil
	}

	// Setup access control.
	if err := r.validateAndReconcileAccessControl(ctx, securityEnabledPods, ignorablePodNames); err != nil {
		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeWarning, ReasonACLUpdateFailed,
			"Failed to set up access control",
		)

		return fmt.Errorf("reconcile access control: %w", err)
	}

	return nil
}

func (r *SingleClusterReconciler) enablingSecurity() bool {
	return r.aeroCluster.Spec.AerospikeAccessControl != nil && r.aeroCluster.Status.AerospikeAccessControl == nil
}

func (r *SingleClusterReconciler) getPodsWithUpdatedConfigForRack(
	ctx context.Context, rackState *RackState) ([]corev1.Pod, error) {
	pods, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return nil, fmt.Errorf(
			"list Pods for rack %d: %w",
			rackState.Rack.ID, err,
		)
	}

	if len(pods) == 0 {
		// No pod found for the rack
		return nil, nil
	}

	confMap, err := r.getConfigMap(ctx, utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision))
	if err != nil {
		return nil, err
	}

	requiredConfHash := confMap.Data[aerospikeConfHashFileName]

	updatedPods := make([]corev1.Pod, 0, len(pods))

	for idx := range pods {
		podName := pods[idx].Name
		podStatus := r.aeroCluster.Status.Pods[podName]

		if podStatus.AerospikeConfigHash == requiredConfHash {
			// Config hash is matching, it means config has been applied
			updatedPods = append(updatedPods, *pods[idx])
		}
	}

	return updatedPods, nil
}

func isContainerNameInStorageVolumeAttachments(
	containerName string, mounts []asdbv1.VolumeAttachment,
) bool {
	for _, mount := range mounts {
		if mount.ContainerName == containerName {
			return true
		}
	}

	return false
}

func getConfiguredRackStateList(aeroCluster *asdbv1.AerospikeCluster) []RackState {
	topology := asdbv1.DistributeItems(
		aeroCluster.Spec.Size, utils.Len32(aeroCluster.Spec.RackConfig.Racks),
	)

	rackStateList := make([]RackState, 0, len(aeroCluster.Spec.RackConfig.Racks))

	racks := aeroCluster.Spec.RackConfig.Racks
	for idx := range racks {
		if topology[idx] == 0 {
			// Skip the rack, if it's size is 0
			continue
		}

		rackStateList = append(
			rackStateList, RackState{
				Rack: &racks[idx],
				Size: topology[idx],
			},
		)
	}

	return rackStateList
}

// TODO: These func are available in client-go@v1.5.2, for now creating our own
func setDefaultsSecretVolumeSource(obj *corev1.SecretVolumeSource) {
	if obj.DefaultMode == nil {
		perm := corev1.SecretVolumeSourceDefaultMode
		obj.DefaultMode = &perm
	}
}

func setDefaultsConfigMapVolumeSource(obj *corev1.ConfigMapVolumeSource) {
	if obj.DefaultMode == nil {
		perm := corev1.ConfigMapVolumeSourceDefaultMode
		obj.DefaultMode = &perm
	}
}

func getContainerVolumeDevice(
	devices []corev1.VolumeDevice, name string,
) *corev1.VolumeDevice {
	for _, device := range devices {
		if device.Name == name {
			return &device
		}
	}

	return nil
}

func getContainerVolumeMount(
	mounts []corev1.VolumeMount, name string,
) *corev1.VolumeMount {
	for _, mount := range mounts {
		if mount.Name == name {
			return &mount
		}
	}

	return nil
}

func getPodVolume(pod *corev1.Pod, name string) *corev1.Volume {
	volumes := pod.Spec.Volumes
	for idx := range volumes {
		if volumes[idx].Name == name {
			return &volumes[idx]
		}
	}

	return nil
}

func getStorageVolume(
	volumes []asdbv1.VolumeSpec, name string,
) *asdbv1.VolumeSpec {
	for idx := range volumes {
		if name == volumes[idx].Name {
			return &volumes[idx]
		}
	}

	return nil
}

func getContainer(
	podContainers []corev1.Container, name string,
) *corev1.Container {
	for idx := range podContainers {
		if name == podContainers[idx].Name {
			return &podContainers[idx]
		}
	}

	return nil
}

func getOriginalPath(path string) string {
	path = strings.TrimPrefix(path, "/workdir/filesystem-volumes")
	path = strings.TrimPrefix(path, "/workdir/block-volumes")

	return path
}

func getPodsBatchList(batchSize *intstr.IntOrString, podList []*corev1.Pod, rackSize int) [][]*corev1.Pod {
	// Error is already handled in validation
	rollingUpdateBatchSize, _ := intstr.GetScaledValueFromIntOrPercent(batchSize, rackSize, false)

	return chunkBy(podList, rollingUpdateBatchSize)
}

func chunkBy[T any](items []*T, chunkSize int) (chunks [][]*T) {
	if chunkSize <= 0 {
		chunkSize = 1
	}

	for chunkSize < len(items) {
		items, chunks = items[chunkSize:], append(chunks, items[0:chunkSize:chunkSize])
	}

	return append(chunks, items)
}

// revisionWaveAction is one half of a scale-up-first revision wave.
type revisionWaveAction int

const (
	revisionWaveNone revisionWaveAction = iota
	revisionWaveScaleUp
	revisionWaveScaleDown
)

// revisionWaveBand is the range a rack's total pod count (old + new revision) stays
// in while its revision changes:
//   - ScaleDownFirst: [target − batch, target]. A batch of old pods leaves before new
//     pods are added, so the rack dips below target and never goes above it.
//   - ScaleUpFirst: [target, target + min(batch, target)]. New
//     pods are added before old pods leave, so the rack never goes below target. The
//     surge is capped at target, so a shrinking rack with a large batch removes old pods
//     before adding any instead of growing past what it already runs.
func revisionWaveBand(strategy asdbv1.RevisionUpdateStrategy, target, batch int32) (floor, ceiling int32) {
	if strategy.IsScaleUpFirst() {
		return target, target + min(batch, target)
	}

	return max(target-batch, 0), target
}

// revisionWaveStep decides the next step of a rack revision change for every strategy.
// The wave logic is the same; only the band from revisionWaveBand differs:
//   - Scale up while the new revision is short of target and the rack is below the
//     band's top: add min(batch, target − new, top − total), with the batch capped at
//     target.
//   - Otherwise scale down while old pods remain and the rack is above the band's
//     bottom: remove min(batch, old, total − bottom), with the full batch.
//
// It stores no state: everything comes from the replica counts, so switching strategy
// in the middle of a migration just continues from where the rack is. A rack below
// the band is filled before any old pod is removed. batch is treated as 1 when it is
// below 1.
func revisionWaveStep(
	strategy asdbv1.RevisionUpdateStrategy, oldReplicas, newReplicas, target, batch int32,
) (action revisionWaveAction, delta int32) {
	if target < 1 {
		return revisionWaveNone, 0
	}

	if batch < 1 {
		batch = 1
	}

	floor, ceiling := revisionWaveBand(strategy, target, batch)
	total := oldReplicas + newReplicas

	if newReplicas < target && total < ceiling {
		return revisionWaveScaleUp, min(batch, target, target-newReplicas, ceiling-total)
	}

	if oldReplicas > 0 && total > floor {
		return revisionWaveScaleDown, min(batch, oldReplicas, total-floor)
	}

	return revisionWaveNone, 0
}

// reconcileRevisionWave runs one revisionWaveStep for a single rack: it scales up the
// new-revision StatefulSet or scales down the old one.
func (r *SingleClusterReconciler) reconcileRevisionWave(
	ctx context.Context, strategy asdbv1.RevisionUpdateStrategy, oldSts, newSts *appsv1.StatefulSet,
	oldRack, newRack *RackState, ignorablePodNames sets.Set[string], oldReplicas, newReplicas, batch int32,
) common.ReconcileResult {
	action, delta := revisionWaveStep(strategy, oldReplicas, newReplicas, newRack.Size, batch)

	switch action {
	case revisionWaveScaleUp:
		r.Log.Info(
			"Replacing rack revision: scaling up new revision",
			"rackID", newRack.Rack.ID, "from", newReplicas, "to", newReplicas+delta,
		)

		tempState := &RackState{Rack: newRack.Rack, Size: newReplicas + delta}
		if res := r.reconcileRack(ctx, newSts, tempState, ignorablePodNames, nil); !res.IsSuccess {
			return res
		}

		return common.ReconcileRequeueAfter(1)

	case revisionWaveScaleDown:
		r.Log.Info(
			"Replacing rack revision: scaling down old revision",
			"statefulSet", utils.GetNamespacedName(oldSts), "batchSize", delta,
		)

		tempState := &RackState{Rack: oldRack.Rack, Size: oldReplicas - delta}
		_, res := r.scaleDownRack(
			ctx, oldSts, tempState, ignorablePodNames,
			r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize,
		)

		return res

	case revisionWaveNone:
	}

	return common.ReconcileSuccess()
}

// reconcileRevisionChanges finishes rack revision changes one rack at a time, in spec
// order. It returns success only when no revision-changed rack has work left.
func (r *SingleClusterReconciler) reconcileRevisionChanges(
	ctx context.Context, configuredRacks []RackState, revisionChangedRacks map[int]revisionChangedRack,
	ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	// A strategy that moves several racks at once would branch off here, before the
	// one-rack-at-a-time loop below.
	for idx := range configuredRacks {
		rackInfo, ok := revisionChangedRacks[configuredRacks[idx].Rack.ID]
		if !ok {
			continue
		}

		if res := r.reconcileRevisionChangedRacks(ctx, rackInfo, ignorablePodNames); !res.IsSuccess {
			return res
		}
	}

	return common.ReconcileSuccess()
}

// setRevisionRollingOutCondition writes the RackRevisionRollingOut condition once per pass.
func (r *SingleClusterReconciler) setRevisionRollingOutCondition(
	ctx context.Context, oldRack, newRack *RackState, oldReplicas, newReplicas int32,
) error {
	strategy := r.aeroCluster.Spec.RackConfig.RevisionUpdateStrategy
	if strategy == "" {
		strategy = asdbv1.RevisionUpdateScaleDownFirst
	}

	return r.setConditions(ctx, metav1.Condition{
		Type:   string(asdbv1.AerospikeClusterConditionRackRevisionRollingOut),
		Status: metav1.ConditionTrue,
		Reason: asdbv1.AerospikeClusterReasonRackRevisionRollingOut,
		Message: fmt.Sprintf(
			"Migrating rack %d from revision %q to %q with %s (old %d, new %d/%d Pods)",
			newRack.Rack.ID, oldRack.Rack.Revision, newRack.Rack.Revision, strategy,
			oldReplicas, newReplicas, newRack.Size,
		),
	})
}

// revisionRack is one revision-changed rack with its two StatefulSets, read once per pass.
type revisionRack struct {
	oldRack, newRack *RackState
	oldSts, newSts   *appsv1.StatefulSet
}

func (rr *revisionRack) oldReplicas() int32 { return ptr.Deref(rr.oldSts.Spec.Replicas, 0) }
func (rr *revisionRack) newReplicas() int32 { return ptr.Deref(rr.newSts.Spec.Replicas, 0) }

// prepareRevisionRack runs the steps every strategy shares before the wave logic. It
// creates the new-revision StatefulSet if needed, then handles the cases that need no
// wave: the old StatefulSet is gone, the old revision is fully drained, or the new
// StatefulSet is above target. It returns the rack when a wave step is needed, and nil
// with the result of what it did otherwise.
func (r *SingleClusterReconciler) prepareRevisionRack(
	ctx context.Context, revisionChangedRackInfo revisionChangedRack, ignorablePodNames sets.Set[string],
) (*revisionRack, common.ReconcileResult) {
	oldRack := revisionChangedRackInfo.oldRack
	newRack := revisionChangedRackInfo.newRack
	targetSize := newRack.Size

	r.Log.Info(
		"Reconciling revision-changed rack", "rackID", newRack.Rack.ID,
		"fromRevision", oldRack.Rack.Revision, "toRevision", newRack.Rack.Revision,
		"targetSize", targetSize,
	)

	newSts, err := r.getSTS(ctx, newRack)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, common.ReconcileError(err)
		}
		// Create new STS
		found, res := r.createEmptyRack(ctx, &RackState{Rack: newRack.Rack, Size: 0})
		if !res.IsSuccess {
			return nil, res
		}

		newSts = found
	}

	oldSts, err := r.getSTS(ctx, oldRack)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, common.ReconcileError(err)
		}

		if err = r.setRevisionRollingOutCondition(ctx, oldRack, newRack, 0, *newSts.Spec.Replicas); err != nil {
			return nil, common.ReconcileError(err)
		}

		// The old STS is not found. This could happen if it was manually deleted.
		// Instead of assuming completion, we now ensure the new rack is scaled up correctly.
		r.Log.Info(
			"Old rack revision STS not found. Ensuring new rack revision STS is at the target size.",
			"oldStsName", utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
				utils.GetRackIdentifier(oldRack.Rack.ID, oldRack.Rack.Revision),
			),
		)

		// Use reconcileRack to bring the new rack to its desired state.
		// This will handle the scale-up logic.
		return nil, r.reconcileRack(ctx, newSts, newRack, ignorablePodNames, nil)
	}

	rack := &revisionRack{oldRack: oldRack, newRack: newRack, oldSts: oldSts, newSts: newSts}
	oldReplicas := rack.oldReplicas()
	newReplicas := rack.newReplicas()

	// The rack reaches its target by alternating scale-up of the new revision StatefulSet with scale-down
	// of the old one over many reconcile passes.
	if err = r.setRevisionRollingOutCondition(ctx, oldRack, newRack, oldReplicas, newReplicas); err != nil {
		return nil, common.ReconcileError(err)
	}

	// rack revision migration completed, delete old revision rack
	if oldReplicas == 0 && newReplicas == targetSize {
		r.Log.Info("Rack migration to new revision completed, deleting old revision",
			"revision", newRack.Rack.Revision)

		return nil, r.deleteRacks(ctx, []asdbv1.Rack{*oldRack.Rack}, ignorablePodNames)
	}

	// Handle oversized new rack
	if newReplicas > targetSize {
		r.Log.Info(
			"Migrating rack to new revisions: reconciling new revision STS to scale down",
			"statefulSet", utils.GetNamespacedName(newSts),
		)

		tempState := &RackState{Rack: newRack.Rack, Size: targetSize}
		_, res := r.scaleDownRack(ctx, newSts, tempState, ignorablePodNames, nil)

		return nil, res
	}

	return rack, common.ReconcileSuccess()
}

// waitForRevisionPodsReady is the readiness gate before any wave step: every pod of every
// StatefulSet of the cluster must be ready, so pods added by the previous step are up
// before anything is removed.
func (r *SingleClusterReconciler) waitForRevisionPodsReady(
	ctx context.Context, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	if asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure) {
		if err := r.waitForAllAerospikeServersReady(ctx, ignorablePodNames); err != nil {
			if errors.Is(err, common.ErrStatefulSetNotReady) {
				r.Log.Error(err, "Timed out waiting for Aerospike server containers to be ready after rack migration, will requeue")
				return common.ReconcileRequeueAfter(1)
			}

			return common.ReconcileError(err)
		}

		return common.ReconcileSuccess()
	}

	if err := r.waitForAllSTSToBeReady(ctx, ignorablePodNames); err != nil {
		if errors.Is(err, common.ErrStatefulSetNotReady) {
			r.Log.Error(err, "Timed out waiting for StatefulSet to be ready after rack migration, will requeue")
			return common.ReconcileRequeueAfter(1)
		}

		return common.ReconcileError(err)
	}

	return common.ReconcileSuccess()
}

// revisionUpdateBatch resolves rollingUpdateBatchSize against a rack's target: the number
// of pods per rack in one wave of a revision change. Unset means 1 for every strategy.
func revisionUpdateBatch(batch *intstr.IntOrString, target int32) int32 {
	value, _ := intstr.GetScaledValueFromIntOrPercent(batch, int(target), true)

	return max(int32(value), 1) //nolint:gosec // a pod count scaled from an int32 target
}

func (r *SingleClusterReconciler) reconcileRevisionChangedRacks(
	ctx context.Context, revisionChangedRackInfo revisionChangedRack, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	rack, res := r.prepareRevisionRack(ctx, revisionChangedRackInfo, ignorablePodNames)
	if rack == nil {
		return res
	}

	if res := r.waitForRevisionPodsReady(ctx, ignorablePodNames); !res.IsSuccess {
		return res
	}

	oldSts, newSts := rack.oldSts, rack.newSts
	oldRack, newRack := rack.oldRack, rack.newRack
	oldReplicas, newReplicas := rack.oldReplicas(), rack.newReplicas()
	targetSize := newRack.Size
	strategy := r.aeroCluster.Spec.RackConfig.RevisionUpdateStrategy
	batchSizeInt32 := revisionUpdateBatch(r.aeroCluster.Spec.RackConfig.RollingUpdateBatchSize, targetSize)

	return r.reconcileRevisionWave(
		ctx, strategy, oldSts, newSts, oldRack, newRack, ignorablePodNames, oldReplicas, newReplicas, batchSizeInt32,
	)
}

// checkRackPodsHealthy fetches the pod list for rackID/rackRevision and
// returns ReconcileError if any non-ignorable pod is server-failed,
// or — when IgnoreSidecarFailure is false — sidecar-not-ready. Returns
// ReconcileSuccess when all pods are healthy.
func (r *SingleClusterReconciler) checkRackPodsHealthy(
	ctx context.Context, rackID int, rackRevision string,
	ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	podList, err := r.getOrderedRackPodList(ctx, rackID, rackRevision)
	if err != nil {
		return common.ReconcileError(
			fmt.Errorf("list Pods for rack %d-%s: %w", rackID, rackRevision, err),
		)
	}

	nonIgnorablePods := getNonIgnorablePods(podList, ignorablePodNames)

	serverFailedPods, _, _ := getServerFailedAndActivePods(nonIgnorablePods, false)

	if len(serverFailedPods) != 0 {
		return common.ReconcileError(
			fmt.Errorf("rack %d-%s has server-failed pods: %s",
				rackID, rackRevision, strings.Join(getPodNames(serverFailedPods), ", ")),
		)
	}

	if !asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure) {
		sidecarNotReadyPods := getSidecarNotReadyPods(nonIgnorablePods)

		if len(sidecarNotReadyPods) != 0 {
			crashed, notCrashed := classifyNotReadyPods(sidecarNotReadyPods)

			if len(crashed) != 0 {
				return common.ReconcileError(
					fmt.Errorf("rack %d-%s has sidecar-crashed pods: %s",
						rackID, rackRevision, strings.Join(getPodNames(crashed), ", ")),
				)
			}

			r.Log.Info("Rack has sidecar-not-ready pods, requeuing",
				"rackID", rackID, "rackRevision", rackRevision,
				"sidecarNotReadyPods", getPodNames(notCrashed))

			return common.ReconcileRequeueAfter(asdbv1.RequeueIntervalSeconds60)
		}
	}

	return common.ReconcileSuccess()
}

// classifyNotReadyPods splits pods into those that have hard-failed
// (CheckPodFailed != nil) and those that are merely still starting up.
// Ready pods are skipped.
func classifyNotReadyPods(pods []*corev1.Pod) (crashed, stillNotReady []*corev1.Pod) {
	for _, pod := range pods {
		if utils.IsPodReady(pod) {
			continue
		}

		if utils.CheckPodFailed(pod) != nil {
			crashed = append(crashed, pod)
		} else {
			stillNotReady = append(stillNotReady, pod)
		}
	}

	return
}

// handleFailedPodsInRack inspects the pods for a rack and drives recovery in
// two phases:
//  1. Server-failed pods are passed to reconcileRack (bypassing
//     migration/quiesce checks) and then force-restarted if still stuck after
//     the reconcile.
//  2. Sidecar-failed pods (when IgnoreSidecarFailure is false) are passed to
//     reconcileRack so that a matching config change can trigger a restart.
func (r *SingleClusterReconciler) handleFailedPodsInRack(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	// 1. Fetch the pods for the rack and if there are failed pods, then reconcile the rack
	podList, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return common.ReconcileError(
			fmt.Errorf("list Pods for rack %d-%s: %w",
				rackState.Rack.ID, rackState.Rack.Revision, err),
		)
	}

	// Server-failed pods — fast path.
	// Passed as podFailure to reconcileRack so that batching is bypassed and
	// migration/quiesce safety checks are skipped; the Aerospike server is not
	// reachable on these pods so those checks cannot succeed anyway.
	serverFailedPods, _, _ := getServerFailedAndActivePods(podList, false)
	serverFailedPods = getNonIgnorablePods(serverFailedPods, ignorablePodNames)

	if len(serverFailedPods) != 0 {
		r.Log.Info("Reconcile the server-failed Pods in the Rack",
			"rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
			"serverFailedPods", getPodNames(serverFailedPods))

		// Revert MFD only when the user has configured OverrideMigrateFillDelay AND at least one
		// pod has a definitive failure (crash, image error, or PodFailed phase). Without an
		// override, MFD was never raised above the config value so there is nothing to revert.
		// If ALL failed pods are merely Unschedulable, preserve the override — the user may have
		// set a large value precisely to tolerate a pod being absent while a node is coming up.
		if r.aeroCluster.Spec.RestartStrategy.GetOverrideMigrateFillDelay() > 0 && r.hasDefinitiveFailure(serverFailedPods) {
			// Include failed pod names in the ignorable set so that the info call inside
			// revertMFDToConfig skips their (dead) Aerospike nodes and doesn't fail.
			ignorableWithFailed := ignorablePodNames.Union(podNamesToSet(serverFailedPods))
			if res := r.revertMFDToConfig(
				ctx, r.getClientPolicy(ctx), ignorableWithFailed, false,
			); !res.IsSuccess {
				return res
			}
		}

		// Return on error or an explicit requeue. reconcileRack can return
		// ReconcileRequeueAfter (Err == nil, RequeueAfter > 0) when a rolling
		// upgrade or restart still has batches left; continuing would
		// force-restart those Pods in the same cycle.
		//
		// Fall through only for {IsSuccess: false, Err: nil, RequeueAfter: 0},
		// which checkPodsFailedAfterRackOp returns to defer scale-up for one
		// cycle. In that case there is no operation needed on the failed Pod —
		// we still want to re-fetch and force-restart genuinely stuck
		// server-failed Pods in the same reconcile cycle.
		if res := r.reconcileRack(
			ctx, found, rackState, ignorablePodNames,
			&failedPodsInfo{pods: serverFailedPods, isServerFailed: true},
		); res.Err != nil || res.Result.RequeueAfter > 0 {
			return res
		}

		r.Log.Info("Reconciled the server-failed Pods in the Rack",
			"rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
			"serverFailedPods", getPodNames(serverFailedPods))

		// Re-fetch to catch pods that are still server-failed after the reconcile
		// above. This covers cases where the config hash already matched the pod's
		// recorded hash (so no restart was triggered by reconcileRack) but the pod
		// is stuck in a bad state — e.g. unschedulable resources were configured
		// and then reverted. Force-restarting sidecar failures is intentionally
		// excluded: a forced restart without a matching config change cannot fix a
		// broken sidecar image or config.
		podList, err = r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
		if err != nil {
			return common.ReconcileError(
				fmt.Errorf("re-fetch Pods for restart check on rack %d-%s: %w",
					rackState.Rack.ID, rackState.Rack.Revision, err),
			)
		}

		serverFailedPods, _, _ = getServerFailedAndActivePods(podList, false)
		serverFailedPods = getNonIgnorablePods(serverFailedPods, ignorablePodNames)

		if len(serverFailedPods) != 0 {
			r.Log.Info("Force-restart the still-failed server Pods in the Rack",
				"rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
				"serverFailedPods", getPodNames(serverFailedPods))

			restartTypeMap := map[string]RestartType{}
			for _, pod := range serverFailedPods {
				restartTypeMap[pod.Name] = podRestart
			}

			if _, res := r.rollingRestartRack(
				ctx, found, rackState, ignorablePodNames, restartTypeMap,
				&failedPodsInfo{pods: serverFailedPods, isServerFailed: true},
			); !res.IsSuccess {
				return res
			}

			r.Log.Info("Force-restarted the server-failed Pods in the Rack",
				"rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
				"serverFailedPods", getPodNames(serverFailedPods))
		}

		// Requeue so the next cycle reads the updated pod-status hashes written
		// by the restarted pods' init containers.
		return common.ReconcileRequeueAfter(1)
	}

	// Sidecar-failed pods — config-change-driven path.
	// These pods have a running Aerospike server but a failing sidecar. They are
	// passed as podFailure to reconcileRack; because their server is still running,
	// rollingRestartPods treats them as activePods and normal safety checks
	// (migration wait, quiesce) apply. getRollingRestartTypePod will restart them
	// only when a matching config change is present (e.g. a fixed sidecar image).
	// We never force-restart sidecar failures — that is server-only (see above).
	if asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure) {
		return common.ReconcileSuccess()
	}

	sidecarNotReadyPods := getSidecarNotReadyPods(podList)
	if len(sidecarNotReadyPods) == 0 {
		return common.ReconcileSuccess()
	}

	r.Log.Info("Reconciling sidecar-not-ready Pods in the Rack",
		"rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
		"sidecarNotReadyPods", getPodNames(sidecarNotReadyPods))

	// Same check as the server-failed path: return on error or an explicit
	// requeue. Fall through only for {IsSuccess: false, Err: nil,
	// RequeueAfter: 0} from checkPodsFailedAfterRackOp so the
	// sidecar-not-ready state is re-evaluated and a requeue is issued.
	if res := r.reconcileRack(ctx, found, rackState, ignorablePodNames,
		&failedPodsInfo{pods: sidecarNotReadyPods, isServerFailed: false},
	); res.Err != nil || res.Result.RequeueAfter > 0 {
		return res
	}

	// Re-fetch to check if the reconcile above resolved the sidecar failures.
	// Requeue regardless so the operator monitors progress on the next tick.
	podList, err = r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return common.ReconcileError(
			fmt.Errorf("re-fetch Pods after sidecar reconcile on rack %d-%s: %w",
				rackState.Rack.ID, rackState.Rack.Revision, err),
		)
	}

	crashedPods, stillNotReadyPods := classifyNotReadyPods(getNonIgnorablePods(podList, ignorablePodNames))

	if len(crashedPods) != 0 {
		return common.ReconcileError(fmt.Errorf(
			"rack %d-%s: pods still crashing after sidecar reconcile: %s",
			rackState.Rack.ID, rackState.Rack.Revision, strings.Join(getPodNames(crashedPods), ", "),
		))
	}

	if len(stillNotReadyPods) != 0 {
		r.Log.Info("Pods not yet ready after sidecar reconcile, requeuing",
			"rackID", rackState.Rack.ID, "rackRevision", rackState.Rack.Revision,
			"notReadyPods", getPodNames(stillNotReadyPods))

		return common.ReconcileRequeueAfter(asdbv1.RequeueIntervalSeconds60)
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) categoriseRacks(ctx context.Context) (configuredRacks []RackState,
	revisionChangedRacks map[int]revisionChangedRack, racksToDelete []asdbv1.Rack, err error) {
	configuredRacks = getConfiguredRackStateList(r.aeroCluster)

	// Revision-changed racks are not considered in the racks to delete.
	racksToDelete, err = r.getRacksToDelete(ctx, configuredRacks)
	if err != nil {
		return configuredRacks, revisionChangedRacks, racksToDelete, err
	}

	oldRacks, err := r.getCurrentRackList(ctx)
	if err != nil {
		return configuredRacks, revisionChangedRacks, racksToDelete, err
	}

	// Find racks that are in the spec but don't have a statefulset yet.
	revisionChangedRacks = make(map[int]revisionChangedRack)

	for idx := range configuredRacks {
		state := &configuredRacks[idx]

		for jdx := range oldRacks {
			oldRack := oldRacks[jdx]
			if state.Rack.ID == oldRack.ID && state.Rack.Revision != oldRack.Revision {
				revisionChangedRacks[state.Rack.ID] = revisionChangedRack{
					oldRack: &RackState{
						Rack: &oldRack,
						Size: state.Size,
					},
					newRack: state,
				}

				break
			}
		}
	}

	return configuredRacks, revisionChangedRacks, racksToDelete, err
}

// allRackStates returns every rack a live pod could belong to: the configured racks, the
// outgoing revision of any rack mid-migration, and racks being deleted. Pods of the latter
// two outlive their entry in the spec, so a spec-only view would not find their rack —
// and it is their own rack's storage config that governs their PVCs, not the incoming one.
func allRackStates(configuredRacks []RackState, revisionChangedRacks map[int]revisionChangedRack,
	racksToDelete []asdbv1.Rack) []RackState {
	rackStates := make([]RackState, 0, len(configuredRacks)+len(revisionChangedRacks)+len(racksToDelete))
	rackStates = append(rackStates, configuredRacks...)

	for id := range revisionChangedRacks {
		rackStates = append(rackStates, *revisionChangedRacks[id].oldRack)
	}

	for idx := range racksToDelete {
		rackStates = append(rackStates, RackState{Rack: &racksToDelete[idx]})
	}

	return rackStates
}

func getWorkDirSubPathVolumeMounts(basePath string) []asdbv1.VolumeAttachment {
	subDirs := []string{asdbv1.WorkDirSubPathSmd, asdbv1.WorkDirSubPathUsr}

	volumeMounts := make([]asdbv1.VolumeAttachment, 0, len(subDirs))

	for _, dir := range subDirs {
		volumeMounts = append(volumeMounts, asdbv1.VolumeAttachment{
			ContainerName: asdbv1.AerospikeServerContainerName,
			Path:          filepath.Join(basePath, dir),
			AttachmentOptions: asdbv1.AttachmentOptions{
				MountOptions: asdbv1.MountOptions{
					SubPath: dir,
				},
			},
		})
	}

	return volumeMounts
}
