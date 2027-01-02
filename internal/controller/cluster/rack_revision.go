package cluster

import (
	"context"
	"errors"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
)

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

		if res := r.reconcileRevisionChangedRack(ctx, rackInfo, ignorablePodNames); !res.IsSuccess {
			return res
		}
	}

	return common.ReconcileSuccess()
}

// reconcileRevisionChangedRack runs one pass of a single rack's revision change: it finishes
// the rack when no scale step is needed, otherwise waits for every pod to be ready and applies
// the next scale step.
func (r *SingleClusterReconciler) reconcileRevisionChangedRack(
	ctx context.Context, revisionChangedRackInfo revisionChangedRack, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	rack, res := r.loadRevisionRack(ctx, revisionChangedRackInfo)
	if !res.IsSuccess {
		return res
	}

	// The rack reaches its target by alternating scale-up of the new revision StatefulSet with scale-down
	// of the old one over many reconcile passes. A finished rack stays revision-changed until status is
	// written at the end of the reconcile, so it is skipped here: otherwise every pass would first
	// report it as migrating, then overwrite that with the rack that is actually migrating.
	if !rack.migrated() {
		if err := r.setRevisionRollingOutCondition(ctx, rack); err != nil {
			return common.ReconcileError(err)
		}
	}

	if handled, res := r.finishRevisionRack(ctx, rack, ignorablePodNames); handled {
		return res
	}

	if res := r.waitForRevisionPodsReady(ctx, ignorablePodNames); !res.IsSuccess {
		return res
	}

	return r.applyRevisionScaleStep(ctx, rack, ignorablePodNames)
}

// setRevisionRollingOutCondition writes the RackRevisionRollingOut condition once per pass.
func (r *SingleClusterReconciler) setRevisionRollingOutCondition(ctx context.Context, rack *revisionRack) error {
	return r.setConditions(ctx, metav1.Condition{
		Type:   string(asdbv1.AerospikeClusterConditionRackRevisionRollingOut),
		Status: metav1.ConditionTrue,
		Reason: asdbv1.AerospikeClusterReasonRackRevisionRollingOut,
		Message: fmt.Sprintf(
			"Migrating rack %d from revision %q to %q with %s (old %d, new %d/%d Pods)",
			rack.newRack.Rack.ID, rack.oldRack.Rack.Revision, rack.newRack.Rack.Revision,
			r.aeroCluster.Spec.RackConfig.GetRevisionUpdateStrategyType(),
			rack.oldReplicas(), rack.newReplicas(), rack.newRack.Size,
		),
	})
}

// revisionRack is one revision-changed rack with its two StatefulSets, read once per pass.
type revisionRack struct {
	oldRack, newRack *RackState
	oldSts, newSts   *appsv1.StatefulSet
}

// oldReplicas is 0 when the old-revision StatefulSet does not exist.
func (rr *revisionRack) oldReplicas() int32 {
	if rr.oldSts == nil {
		return 0
	}

	return ptr.Deref(rr.oldSts.Spec.Replicas, 0)
}

func (rr *revisionRack) newReplicas() int32 { return ptr.Deref(rr.newSts.Spec.Replicas, 0) }

// migrated reports whether the rack's revision change is finished: the old StatefulSet is
// gone and the new one is at its target size.
func (rr *revisionRack) migrated() bool {
	return rr.oldSts == nil && rr.newReplicas() == rr.newRack.Size
}

// loadRevisionRack reads both StatefulSets of a revision-changed rack and creates the new
// one if missing. A missing old StatefulSet is left nil (zero old pods).
func (r *SingleClusterReconciler) loadRevisionRack(
	ctx context.Context, revisionChangedRackInfo revisionChangedRack,
) (*revisionRack, common.ReconcileResult) {
	oldRack := revisionChangedRackInfo.oldRack
	newRack := revisionChangedRackInfo.newRack

	r.Log.Info(
		"Reconciling revision-changed rack", "rackID", newRack.Rack.ID,
		"fromRevision", oldRack.Rack.Revision, "toRevision", newRack.Rack.Revision,
		"targetSize", newRack.Size,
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
	if err != nil && !k8serrors.IsNotFound(err) {
		return nil, common.ReconcileError(err)
	}

	return &revisionRack{oldRack: oldRack, newRack: newRack, oldSts: oldSts, newSts: newSts},
		common.ReconcileSuccess()
}

// finishRevisionRack takes a revision-changed rack straight to its final state when no scale
// step is needed: the old StatefulSet is gone, the migration is done, or the new StatefulSet
// is above target. handled is false when a scale step is due.
func (r *SingleClusterReconciler) finishRevisionRack(
	ctx context.Context, rack *revisionRack, ignorablePodNames sets.Set[string],
) (handled bool, res common.ReconcileResult) {
	oldRack, newRack := rack.oldRack, rack.newRack
	oldReplicas, newReplicas := rack.oldReplicas(), rack.newReplicas()
	targetSize := newRack.Size

	if rack.oldSts == nil {
		// The old STS is gone, for example deleted by hand: bring the new one to its target.
		r.Log.Info(
			"Old rack revision STS not found. Ensuring new rack revision STS is at the target size.",
			"oldStsName", utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
				utils.GetRackIdentifier(oldRack.Rack.ID, oldRack.Rack.Revision),
			),
		)

		return true, r.reconcileRack(ctx, rack.newSts, newRack, ignorablePodNames, nil)
	}

	// rack revision migration completed, delete old revision rack
	if oldReplicas == 0 && newReplicas == targetSize {
		r.Log.Info("Rack migration to new revision completed, deleting old revision",
			"revision", newRack.Rack.Revision)

		return true, r.deleteRacks(ctx, []asdbv1.Rack{*oldRack.Rack}, ignorablePodNames)
	}

	// Handle oversized new rack
	if newReplicas > targetSize {
		r.Log.Info(
			"Migrating rack to new revisions: reconciling new revision STS to scale down",
			"statefulSet", utils.GetNamespacedName(rack.newSts),
		)

		tempState := &RackState{Rack: newRack.Rack, Size: targetSize}
		_, res := r.scaleDownRack(ctx, rack.newSts, tempState, ignorablePodNames, nil)

		return true, res
	}

	return false, common.ReconcileSuccess()
}

// waitForRevisionPodsReady is the readiness gate before any scale step: every pod of every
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

// applyRevisionScaleStep applies one nextRevisionScaleStep to a single rack: it scales up
// the new-revision StatefulSet or scales down the old one.
func (r *SingleClusterReconciler) applyRevisionScaleStep(
	ctx context.Context, rack *revisionRack, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	rackConfig := &r.aeroCluster.Spec.RackConfig
	oldRack, newRack := rack.oldRack, rack.newRack
	oldReplicas, newReplicas := rack.oldReplicas(), rack.newReplicas()
	delta := nextRevisionScaleStep(
		rackConfig.GetRevisionUpdateStrategyType(), oldReplicas, newReplicas, newRack.Size,
		rackConfig.GetRevisionUpdateBatchCount(newRack.Size),
	)

	if delta > 0 {
		r.Log.Info(
			"Replacing rack revision: scaling up new revision",
			"rackID", newRack.Rack.ID, "from", newReplicas, "to", newReplicas+delta,
		)

		tempState := &RackState{Rack: newRack.Rack, Size: newReplicas + delta}
		if res := r.reconcileRack(ctx, rack.newSts, tempState, ignorablePodNames, nil); !res.IsSuccess {
			return res
		}

		return common.ReconcileRequeueAfter(1)
	}

	if delta < 0 {
		removed := -delta
		r.Log.Info(
			"Replacing rack revision: scaling down old revision",
			"statefulSet", utils.GetNamespacedName(rack.oldSts), "batchSize", removed,
		)

		tempState := &RackState{Rack: oldRack.Rack, Size: oldReplicas - removed}
		_, res := r.scaleDownRack(
			ctx, rack.oldSts, tempState, ignorablePodNames, revisionScaleDownBatch(rackConfig, removed),
		)

		return res
	}

	return common.ReconcileSuccess()
}

// nextRevisionScaleStep decides the next scale step of a rack revision change for every
// strategy. It returns a signed pod count: positive adds that many new-revision pods,
// negative removes that many old-revision pods, and 0 means the rack is done. The logic
// is the same for every strategy; only the bounds from rackPodCountBounds differ:
//   - Scale up while the new revision is short of target and the rack is below maxPods:
//     add min(batch, target − new, maxPods − total).
//   - Otherwise scale down while old pods remain and the rack is above minPods:
//     remove min(batch, old, total − minPods), with the full batch.
//
// It stores no state: everything comes from the replica counts, so switching strategy
// in the middle of a migration just continues from where the rack is. A rack below
// minPods is filled before any old pod is removed. A target of 0 drains the old pods.
// batch is treated as 1 when it is below 1.
func nextRevisionScaleStep(
	strategy asdbv1.RevisionUpdateStrategyType, oldReplicas, newReplicas, target, batch int32,
) int32 {
	if batch < 1 {
		batch = 1
	}

	minPods, maxPods := rackPodCountBounds(strategy, target, batch)
	total := oldReplicas + newReplicas

	if newReplicas < target && total < maxPods {
		return min(batch, target-newReplicas, maxPods-total)
	}

	if oldReplicas > 0 && total > minPods {
		return -min(batch, oldReplicas, total-minPods)
	}

	return 0
}

// rackPodCountBounds is the fewest and most pods (old + new revision) a rack may run
// while its revision changes:
//   - ScaleDownFirst: [target − batch, target]. A batch of old pods leaves before new
//     pods are added, so the rack dips below target and never goes above it.
//   - ScaleUpFirst: [target, target + min(batch, target)]. New
//     pods are added before old pods leave, so the rack never goes below target. The
//     surge is capped at target, so a shrinking rack with a large batch removes old pods
//     before adding any instead of growing past what it already runs.
func rackPodCountBounds(strategy asdbv1.RevisionUpdateStrategyType, target, batch int32) (minPods, maxPods int32) {
	if strategy.IsScaleUpFirst() {
		return target, target + min(batch, target)
	}

	return max(target-batch, 0), target
}

// revisionScaleDownBatch is the batch scaleDownRack splits a step's leaving old-revision pods
// into. A ScaleDownFirst rack sized by rollingUpdateBatchSize passes that setting through, as
// before revisionUpdateStrategy.batchSize existed, so those clusters keep their exact behaviour. In
// every other case the step's delta, already resolved against the rack's target, leaves as
// one batch, so a percentage means the same pod count when adding and when removing pods.
func revisionScaleDownBatch(rackConfig *asdbv1.RackConfig, delta int32) *intstr.IntOrString {
	if !rackConfig.GetRevisionUpdateStrategyType().IsScaleUpFirst() && !rackConfig.HasRevisionUpdateBatchSize() {
		return rackConfig.RollingUpdateBatchSize
	}

	batch := intstr.FromInt32(delta)

	return &batch
}
