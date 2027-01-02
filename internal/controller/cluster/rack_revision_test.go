package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// walkRevisionScaleSteps runs nextRevisionScaleStep to completion and returns every total
// seen and every step taken: positive adds new-revision pods, negative removes old-revision pods.
func walkRevisionScaleSteps(
	t *testing.T, strategy asdbv1.RevisionUpdateStrategyType, old, newReplicas, target, batch int32,
) (totals, steps []int32) {
	t.Helper()

	totals = append(totals, old+newReplicas)

	for range 100 {
		delta := nextRevisionScaleStep(strategy, old, newReplicas, target, batch)

		switch {
		case delta > 0:
			newReplicas += delta
		case delta < 0:
			old += delta
		default:
			require.Equal(t, int32(0), old, "stopped with old pods left")
			require.Equal(t, target, newReplicas, "stopped before the new revision reached target")

			return totals, steps
		}

		steps = append(steps, delta)

		totals = append(totals, old+newReplicas)
	}

	t.Fatal("revision change did not finish")

	return nil, nil
}

func TestNextRevisionScaleStep(t *testing.T) {
	tests := []struct {
		name                            string
		strategy                        asdbv1.RevisionUpdateStrategyType
		wantSteps                       []int32
		old, newReplicas, target, batch int32
	}{
		{
			name: "ScaleUpFirst batch 2 adds before it removes", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 4, target: 4, batch: 2, wantSteps: []int32{2, -2, 2, -2},
		},
		{
			name: "ScaleUpFirst batch 1 surges by one pod", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 4, target: 4, batch: 1, wantSteps: []int32{1, -1, 1, -1, 1, -1, 1, -1},
		},
		{
			name: "ScaleUpFirst batch below 1 becomes 1", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 2, target: 2, batch: 0, wantSteps: []int32{1, -1, 1, -1},
		},
		{
			name: "ScaleUpFirst batch is capped at the rack size", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 4, target: 4, batch: 100, wantSteps: []int32{4, -4},
		},
		{
			name: "ScaleUpFirst fills a rack below target first", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 2, target: 4, batch: 2, wantSteps: []int32{2, 2, -2},
		},
		{
			// 6 -> 2: old pods go down to target in one step; the rack never grows past 6.
			name: "ScaleUpFirst shrink uses the full batch to scale down", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 6, target: 2, batch: 5, wantSteps: []int32{-4, 2, -2},
		},
		{
			// 10 -> 6: the scale-up is capped at target (ceiling 12), the scale-down is not.
			name: "ScaleUpFirst shrink caps the surge at target", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 10, target: 6, batch: 8, wantSteps: []int32{2, -6, 4, -4},
		},
		{
			name: "ScaleDownFirst removes before it adds", strategy: asdbv1.RevisionUpdateScaleDownFirst,
			old: 4, target: 4, batch: 2, wantSteps: []int32{-2, 2, -2, 2},
		},
		{
			// The cluster shrank so this rack gets no pods: its old pods still drain.
			name: "ScaleUpFirst target 0 drains the old revision", strategy: asdbv1.RevisionUpdateScaleUpFirst,
			old: 3, target: 0, batch: 2, wantSteps: []int32{-2, -1},
		},
		{
			name: "ScaleDownFirst target 0 drains the old revision", strategy: asdbv1.RevisionUpdateScaleDownFirst,
			old: 3, target: 0, batch: 2, wantSteps: []int32{-2, -1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, steps := walkRevisionScaleSteps(t, tt.strategy, tt.old, tt.newReplicas, tt.target, tt.batch)
			require.Equal(t, tt.wantSteps, steps)
		})
	}
}

func TestNextRevisionScaleStepStaysWithinPodCountBounds(t *testing.T) {
	for old := int32(0); old <= 12; old++ {
		for target := int32(0); target <= 8; target++ {
			for batch := int32(1); batch <= 10; batch++ {
				totals, _ := walkRevisionScaleSteps(t, asdbv1.RevisionUpdateScaleUpFirst, old, 0, target, batch)
				upBatch := min(batch, target)

				for _, total := range totals[1:] {
					require.GreaterOrEqual(t, total, min(target, old),
						"old %d target %d batch %d went below target", old, target, batch)
					require.LessOrEqual(t, total, max(old, target+upBatch),
						"old %d target %d batch %d went above maxPods", old, target, batch)
				}
			}
		}
	}
}

func TestRevisionScaleDownBatch(t *testing.T) {
	rolling := intstr.FromString("50%")
	revision := intstr.FromInt32(2)

	tests := []struct {
		rackConfig asdbv1.RackConfig
		want       *intstr.IntOrString
		name       string
	}{
		{
			name:       "ScaleDownFirst without batchSize passes rollingUpdateBatchSize through",
			rackConfig: asdbv1.RackConfig{RollingUpdateBatchSize: &rolling},
			want:       &rolling,
		},
		{
			name: "ScaleDownFirst with batchSize removes the step in one batch",
			rackConfig: asdbv1.RackConfig{
				RollingUpdateBatchSize: &rolling, RevisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: &revision},
			},
			want: ptr.To(intstr.FromInt32(3)),
		},
		{
			name: "ScaleUpFirst removes the step in one batch",
			rackConfig: asdbv1.RackConfig{
				RollingUpdateBatchSize: &rolling,
				RevisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{Type: asdbv1.RevisionUpdateScaleUpFirst},
			},
			want: ptr.To(intstr.FromInt32(3)),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, revisionScaleDownBatch(&test.rackConfig, 3))
		})
	}
}

// masterScaleDownFirstStep is the ScaleDownFirst rule as it was written inline before the
// shared scale-step logic: scale up while the rack is below target, else remove a batch of old pods.
func masterScaleDownFirstStep(old, newReplicas, target, batch int32) int32 {
	batch = max(batch, 1)
	total := old + newReplicas

	if total < target && newReplicas < target {
		return min(batch, target-total)
	}

	if old > 0 {
		return -min(batch, old)
	}

	return 0
}

func TestNextRevisionScaleStepScaleDownFirstMatchesMaster(t *testing.T) {
	for old := int32(0); old <= 12; old++ {
		for newReplicas := int32(0); newReplicas <= 12; newReplicas++ {
			for target := int32(0); target <= 8; target++ {
				// The revision path never runs a step with the new revision above target:
				// finishRevisionRack trims it first.
				if newReplicas > target {
					continue
				}

				for batch := int32(0); batch <= 10; batch++ {
					want := masterScaleDownFirstStep(old, newReplicas, target, batch)
					got := nextRevisionScaleStep(
						asdbv1.RevisionUpdateScaleDownFirst, old, newReplicas, target, batch,
					)

					require.Equal(t, want, got,
						"old %d new %d target %d batch %d", old, newReplicas, target, batch)
				}
			}
		}
	}
}

func TestRevisionRackMigrated(t *testing.T) {
	sts := func(replicas int32) *appsv1.StatefulSet {
		return &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(replicas)}}
	}

	tests := []struct {
		oldSts *appsv1.StatefulSet
		newSts *appsv1.StatefulSet
		name   string
		want   bool
	}{
		{name: "old gone and new at target", oldSts: nil, newSts: sts(3), want: true},
		{name: "old gone, new below target (old deleted by hand)", oldSts: nil, newSts: sts(1), want: false},
		{name: "old drained but not deleted yet", oldSts: sts(0), newSts: sts(3), want: false},
		{name: "migration in flight", oldSts: sts(2), newSts: sts(1), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rack := &revisionRack{newRack: &RackState{Size: 3}, oldSts: tt.oldSts, newSts: tt.newSts}
			require.Equal(t, tt.want, rack.migrated())
		})
	}
}
