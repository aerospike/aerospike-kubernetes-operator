package cluster

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
)

const (
	testVolume  = "data-1"
	testPodName = clusterName + "-1-0"
	testPVCName = testVolume + "-" + testPodName
)

func expansionCluster(mode corev1.PersistentVolumeMode) *asdbv1.AerospikeCluster {
	aeroCluster := newTestAerospikeCluster(namespace, clusterName)
	aeroCluster.Spec.RackConfig.Racks[0].Storage = asdbv1.AerospikeStorageSpec{
		Volumes: []asdbv1.VolumeSpec{{
			Name: testVolume,
			Source: asdbv1.VolumeSource{
				PersistentVolume: &asdbv1.PersistentVolumeSpec{
					StorageClass: "expandable",
					VolumeMode:   mode,
					Size:         resource.MustParse("2Gi"),
				},
			},
			Aerospike: &asdbv1.AerospikeServerVolumeAttachment{Path: "/dev/" + testVolume},
		}},
	}

	return aeroCluster
}

func expansionPVC(testPodName, requested, capacity string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testVolume + "-" + testPodName,
			Namespace:   namespace,
			Labels:      utils.LabelsForAerospikeClusterRack(clusterName, 1, ""),
			Annotations: map[string]string{storageVolumeAnnotationKey: testVolume},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(requested)},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(capacity)},
		},
	}
}

func expansionSTS(templateSize string) *appsv1.StatefulSet {
	replicas := int32(1)

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-1", Namespace: namespace},
		Spec: appsv1.StatefulSetSpec{
			Replicas: &replicas,
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
				ObjectMeta: metav1.ObjectMeta{Name: testVolume},
				Spec: corev1.PersistentVolumeClaimSpec{
					Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(templateSize)},
					},
				},
			}},
		},
	}
}

const (
	gib        = int64(1) << 30
	testPodUID = "pod-uid-1"
)

var testASDStartedAt = metav1.NewTime(time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC))

// asdRunningPod returns a rack pod whose aerospike-server container is running.
func asdRunningPod() *corev1.Pod {
	pod := expansionPod()
	pod.UID = testPodUID
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  asdbv1.AerospikeServerContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: testASDStartedAt}},
	}}

	return pod
}

func markedRunningPod() *corev1.Pod {
	pod := asdRunningPod()
	pod.Annotations = map[string]string{volumeExpansionRestartAnnotation: "true"}

	return pod
}

func pendingInitPVC(t *testing.T, requested, capacity string, state volumeExpansionInit) *corev1.PersistentVolumeClaim {
	t.Helper()

	raw, err := json.Marshal(state)
	require.NoError(t, err)

	pvc := expansionPVC(testPodName, requested, capacity)
	pvc.Annotations[volumeExpansionInitAnnotation] = string(raw)

	return pvc
}

func matchingInit(offset int64) volumeExpansionInit {
	return volumeExpansionInit{
		Offset: offset, PodUID: testPodUID, ContainerStartedAt: "2026-11-30T15:00:00Z",
	}
}

// fakeDevice stubs podExec: blockdev returns size, every command is recorded.
type fakeDevice struct {
	size     int64
	commands [][]string
}

func stubPodExec(t *testing.T, size int64) *fakeDevice {
	t.Helper()

	device := &fakeDevice{size: size}
	orig := podExec

	podExec = func(_ *SingleClusterReconciler, _ types.NamespacedName, cmd []string) (string, string, error) {
		device.commands = append(device.commands, cmd)

		if cmd[0] == "blockdev" {
			return strconv.FormatInt(device.size, 10) + "\r\n", "", nil
		}

		return "", "", nil
	}

	t.Cleanup(func() { podExec = orig })

	return device
}

func (d *fakeDevice) zeroouts() [][]string {
	var out [][]string

	for _, cmd := range d.commands {
		if cmd[0] == "sh" && cmd[3] == "zero-range" {
			out = append(out, cmd)
		}
	}

	return out
}

func expansionPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
			Labels:    utils.LabelsForAerospikeClusterRack(clusterName, 1, ""),
		},
	}
}

func getTestPVC(t *testing.T, r *SingleClusterReconciler) *corev1.PersistentVolumeClaim {
	t.Helper()

	pvc := &corev1.PersistentVolumeClaim{}
	require.NoError(t, r.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: testPVCName}, pvc))

	return pvc
}

func getTestPod(t *testing.T, r *SingleClusterReconciler) *corev1.Pod {
	t.Helper()

	pod := &corev1.Pod{}
	require.NoError(t, r.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: testPodName}, pod))

	return pod
}

func TestReconcileRackVolumeExpansion(t *testing.T) {
	t.Run("block PVC below the spec is expanded, its device size recorded and its pod marked", func(t *testing.T) {
		stubPodExec(t, gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			asdRunningPod(), expansionPVC(testPodName, "1Gi", "1Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess, "must requeue until the expansion completes")
		require.NoError(t, res.Err)

		pvc := getTestPVC(t, r)
		requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		require.Equal(t, "2Gi", requested.String())
		require.Contains(t, getTestPod(t, r).Annotations, volumeExpansionRestartAnnotation)

		state := volumeExpansionInit{}
		require.NoError(t, json.Unmarshal([]byte(pvc.Annotations[volumeExpansionInitAnnotation]), &state))
		require.Equal(t, matchingInit(gib), state)
	})

	t.Run("pending init keeps the offset of the earlier expansion", func(t *testing.T) {
		device := stubPodExec(t, 2*gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		aeroCluster.Spec.RackConfig.Racks[0].Storage.Volumes[0].Source.PersistentVolume.Size = resource.MustParse("3Gi")
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			markedRunningPod(), pendingInitPVC(t, "2Gi", "2Gi", matchingInit(gib)))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))
		require.NoError(t, res.Err)

		state := volumeExpansionInit{}
		require.NoError(t, json.Unmarshal([]byte(getTestPVC(t, r).Annotations[volumeExpansionInitAnnotation]), &state))
		require.Equal(t, gib, state.Offset)
		require.Empty(t, device.commands, "the device must not be measured again")
	})

	t.Run("capacity reached but device not grown in the pod keeps requeuing", func(t *testing.T) {
		device := stubPodExec(t, gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			markedRunningPod(), pendingInitPVC(t, "2Gi", "2Gi", matchingInit(gib)))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess, "must requeue: nothing else triggers a reconcile when the device grows")
		require.NoError(t, res.Err)

		device.size = 2 * gib

		_, res = r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))
		require.True(t, res.IsSuccess)
	})

	t.Run("failed resize reverted in the spec is not waited for", func(t *testing.T) {
		device := stubPodExec(t, gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		aeroCluster.Spec.RackConfig.Racks[0].Storage.Volumes[0].Source.PersistentVolume.Size = resource.MustParse("1Gi")
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			markedRunningPod(), pendingInitPVC(t, "2Gi", "1Gi", matchingInit(gib)))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.True(t, res.IsSuccess)
		require.Empty(t, device.commands)
		require.Contains(t, getTestPVC(t, r).Annotations, volumeExpansionInitAnnotation,
			"kept for a resize that completes later")
	})

	t.Run("block PVC is not expanded while asd is not running", func(t *testing.T) {
		device := stubPodExec(t, gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			expansionPod(), expansionPVC(testPodName, "1Gi", "1Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess)
		require.NoError(t, res.Err)

		requested := getTestPVC(t, r).Spec.Resources.Requests[corev1.ResourceStorage]
		require.Equal(t, "1Gi", requested.String())
		require.Empty(t, device.commands)
	})

	t.Run("filesystem PVC is expanded without marking the pod", func(t *testing.T) {
		aeroCluster := expansionCluster(corev1.PersistentVolumeFilesystem)
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			expansionPod(), expansionPVC(testPodName, "1Gi", "1Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess)

		requested := getTestPVC(t, r).Spec.Resources.Requests[corev1.ResourceStorage]
		require.Equal(t, "2Gi", requested.String())
		require.NotContains(t, getTestPod(t, r).Annotations, volumeExpansionRestartAnnotation)
	})

	t.Run("expansion in progress keeps requeuing without a new patch", func(t *testing.T) {
		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)

		var pvcPatches int

		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{
			Patch: func(
				ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption,
			) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					pvcPatches++
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		}, expansionPod(), expansionPVC(testPodName, "2Gi", "1Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess)
		require.Zero(t, pvcPatches)
	})

	t.Run("PVC larger than the spec is never shrunk", func(t *testing.T) {
		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
			expansionPod(), expansionPVC(testPodName, "3Gi", "3Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("2Gi"), newTestRackState(aeroCluster))

		require.True(t, res.IsSuccess)

		requested := getTestPVC(t, r).Spec.Resources.Requests[corev1.ResourceStorage]
		require.Equal(t, "3Gi", requested.String())
		require.NotContains(t, getTestPod(t, r).Annotations, volumeExpansionRestartAnnotation)
	})

	t.Run("nothing to do when PVCs match the spec, whatever the template", func(t *testing.T) {
		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)

		var stsChanged bool

		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*appsv1.StatefulSet); ok {
					stsChanged = true
				}

				return c.Delete(ctx, obj, opts...)
			},
		}, expansionPod(), expansionPVC(testPodName, "2Gi", "2Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.True(t, res.IsSuccess)
		require.False(t, stsChanged, "the StatefulSet template is never realigned by the operator")
	})

	t.Run("expansion refused by the API server is reported", func(t *testing.T) {
		stubPodExec(t, gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{
			Patch: func(
				ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption,
			) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return k8serrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, obj.GetName(),
						errForbiddenExpansion)
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		}, asdRunningPod(), expansionPVC(testPodName, "1Gi", "1Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess)
		require.Error(t, res.Err)

		requested := getTestPVC(t, r).Spec.Resources.Requests[corev1.ResourceStorage]
		require.Equal(t, "1Gi", requested.String())
		require.NotContains(t, getTestPod(t, r).Annotations, volumeExpansionRestartAnnotation,
			"a refused expansion must not leave the pod marked for a warm restart")
	})

	t.Run("mark of an earlier expansion survives a refused one", func(t *testing.T) {
		stubPodExec(t, gib)

		aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
		pod := markedRunningPod()

		r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{
			Patch: func(
				ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption,
			) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return errForbiddenExpansion
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		}, pod, expansionPVC(testPodName, "1Gi", "1Gi"))

		_, res := r.reconcileRackVolumeExpansion(context.TODO(), expansionSTS("1Gi"), newTestRackState(aeroCluster))

		require.False(t, res.IsSuccess)
		require.Contains(t, getTestPod(t, r).Annotations, volumeExpansionRestartAnnotation)
	})
}

var errForbiddenExpansion = k8serrors.NewBadRequest("only dynamically provisioned pvc can be resized")

func TestIsVolumeExpansionRestartNeeded(t *testing.T) {
	tests := []struct {
		pod        *corev1.Pod
		pvc        func(t *testing.T) *corev1.PersistentVolumeClaim
		name       string
		deviceSize int64
		want       bool
	}{
		{
			name: "not marked", pod: asdRunningPod(), deviceSize: 2 * gib,
			pvc: func(*testing.T) *corev1.PersistentVolumeClaim { return expansionPVC(testPodName, "2Gi", "2Gi") },
		},
		{
			name: "marked, expansion pending", pod: markedRunningPod(), deviceSize: gib,
			pvc: func(t *testing.T) *corev1.PersistentVolumeClaim {
				return pendingInitPVC(t, "2Gi", "1Gi", matchingInit(gib))
			},
		},
		{
			name: "marked, capacity reached but device not grown in the pod", pod: markedRunningPod(), deviceSize: gib,
			pvc: func(t *testing.T) *corev1.PersistentVolumeClaim {
				return pendingInitPVC(t, "2Gi", "2Gi", matchingInit(gib))
			},
		},
		{
			name: "marked, capacity reached and device grown", pod: markedRunningPod(), deviceSize: 2 * gib, want: true,
			pvc: func(t *testing.T) *corev1.PersistentVolumeClaim {
				return pendingInitPVC(t, "2Gi", "2Gi", matchingInit(gib))
			},
		},
		{
			name: "marked, no pending init (filesystem or already initialized)", pod: markedRunningPod(),
			deviceSize: gib, want: true,
			pvc: func(*testing.T) *corev1.PersistentVolumeClaim { return expansionPVC(testPodName, "2Gi", "2Gi") },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubPodExec(t, tt.deviceSize)

			aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
			r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, tt.pod, tt.pvc(t))

			got, err := r.isVolumeExpansionRestartNeeded(context.TODO(), newTestRackState(aeroCluster), tt.pod)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestInitExpandedVolumes(t *testing.T) {
	restartedPod := func() *corev1.Pod {
		pod := markedRunningPod()
		pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(testASDStartedAt.Add(time.Minute))

		return pod
	}

	tests := []struct {
		pod         *corev1.Pod
		name        string
		deviceSize  int64
		wantZeroout []string
		wantCleared bool
	}{
		{
			name: "same asd, device grown: added range zeroed", pod: markedRunningPod(), deviceSize: 3 * gib,
			wantZeroout: []string{
				"sh", "-c", zeroRangeScript, "zero-range", "/dev/" + testVolume,
				strconv.FormatInt(gib, 10), strconv.FormatInt(2*gib, 10),
			},
			wantCleared: true,
		},
		{
			name: "same asd, device not grown yet: state kept", pod: markedRunningPod(), deviceSize: gib,
		},
		{
			name: "asd restarted since the measurement: range left alone", pod: restartedPod(), deviceSize: 2 * gib,
			wantCleared: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := stubPodExec(t, tt.deviceSize)

			aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
			r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{},
				tt.pod, pendingInitPVC(t, "2Gi", "2Gi", matchingInit(gib)))

			require.NoError(t, r.initExpandedVolumes(context.TODO(), newTestRackState(aeroCluster), tt.pod))

			if tt.wantZeroout == nil {
				require.Empty(t, device.zeroouts())
			} else {
				require.Equal(t, [][]string{tt.wantZeroout}, device.zeroouts())
			}

			_, pending := getTestPVC(t, r).Annotations[volumeExpansionInitAnnotation]
			require.Equal(t, !tt.wantCleared, pending)
		})
	}
}

func TestClearVolumeExpansionRestartMark(t *testing.T) {
	pod := expansionPod()
	pod.Annotations = map[string]string{volumeExpansionRestartAnnotation: "true", "keep": "me"}

	aeroCluster := expansionCluster(corev1.PersistentVolumeBlock)
	r := newTestReconciler(t, aeroCluster, &interceptor.Funcs{}, pod)

	require.NoError(t, r.clearVolumeExpansionRestartMark(context.TODO(), getTestPod(t, r)))

	annotations := getTestPod(t, r).Annotations
	require.NotContains(t, annotations, volumeExpansionRestartAnnotation)
	require.Equal(t, "me", annotations["keep"])
}

func TestGetPVCResizeFailure(t *testing.T) {
	pvc := func(mutate func(*corev1.PersistentVolumeClaim)) *corev1.PersistentVolumeClaim {
		p := expansionPVC("p", "2Gi", "1Gi")
		mutate(p)

		return p
	}

	require.Empty(t, getPVCResizeFailure(pvc(func(*corev1.PersistentVolumeClaim) {})))
	require.Empty(t, getPVCResizeFailure(pvc(func(p *corev1.PersistentVolumeClaim) {
		p.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{
			corev1.ResourceStorage: corev1.PersistentVolumeClaimControllerResizeInProgress,
		}
	})))
	require.Equal(t, "ControllerResizeInfeasible", getPVCResizeFailure(pvc(func(p *corev1.PersistentVolumeClaim) {
		p.Status.AllocatedResourceStatuses = map[corev1.ResourceName]corev1.ClaimResourceStatus{
			corev1.ResourceStorage: corev1.PersistentVolumeClaimControllerResizeInfeasible,
		}
	})))
	require.Contains(t, getPVCResizeFailure(pvc(func(p *corev1.PersistentVolumeClaim) {
		p.Status.Conditions = []corev1.PersistentVolumeClaimCondition{{
			Type: corev1.PersistentVolumeClaimNodeResizeError, Status: corev1.ConditionTrue, Message: "disk full",
		}}
	})), "disk full")
}
