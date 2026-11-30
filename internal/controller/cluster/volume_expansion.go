package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	webhookv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/internal/webhook/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
)

// volumeExpansionRestartAnnotation marks a pod whose block device was expanded: asd reads the device size
// at start, so the pod needs a warm restart once the expansion completes. It is set before the PVC patch
// and cleared after the restart, so an operator restart in between never skips it.
const volumeExpansionRestartAnnotation = "aerospike.com/volume-expansion-restart"

// volumeExpansionInitAnnotation is set on a block PVC in the same patch that grows it, and holds a
// volumeExpansionInit. The added range is zeroed before asd is restarted on the grown device: a cold start
// sweeps the device until 10 empty write blocks, so stale data right after the used range would be loaded.
// It lives on the PVC rather than the pod so that it survives a pod recreation.
const volumeExpansionInitAnnotation = "aerospike.com/volume-expansion-init"

const volumeExpansionRequeueInterval = 10

// volumeExpansionInit records where the added range of a block device starts, and which asd process was
// running when it was measured. asd never wrote past Offset, since that space did not exist yet.
type volumeExpansionInit struct {
	// Offset is the device size in bytes, read inside the pod before the PVC was grown.
	Offset int64 `json:"offset"`
	// PodUID and ContainerStartedAt identify the aerospike-server container that was running. If either
	// changed, asd may have cold started on the grown device and indexed the added range, and zeroing it
	// would corrupt data: the range is then left alone and a warning is raised.
	PodUID             string `json:"podUID"`
	ContainerStartedAt string `json:"containerStartedAt"`
}

// errPodNotReadyForExpansion means the PVC cannot be grown yet: its pod is missing or asd is not running, so
// the device size before expansion cannot be measured.
var errPodNotReadyForExpansion = errors.New("pod not running, cannot measure the block device before expansion")

// podExec runs a command in the aerospike-server container. It is a variable so that tests can stub it.
var podExec = func(
	r *SingleClusterReconciler, pod types.NamespacedName, cmd []string,
) (stdout, stderr string, err error) {
	return utils.Exec(pod, asdbv1.AerospikeServerContainerName, cmd, r.KubeClient, r.KubeConfig)
}

// reconcileRackVolumeExpansion grows the rack's PVCs to the persistent volume sizes of the spec and waits for
// the expansion to complete. PVCs are never shrunk. The StatefulSet volumeClaimTemplates are left as they
// are, since they are immutable: a PVC created later from the old template is grown by this same path.
func (r *SingleClusterReconciler) reconcileRackVolumeExpansion(
	ctx context.Context, found *appsv1.StatefulSet, rackState *RackState,
) (*appsv1.StatefulSet, common.ReconcileResult) {
	volumes := webhookv1.GetPVsVolumesFromStorage(&rackState.Rack.Storage)
	if len(volumes) == 0 {
		return found, common.ReconcileSuccess()
	}

	pvcs, err := r.getRackPVCList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return found, common.ReconcileError(fmt.Errorf("list PVCs for rack %d: %w", rackState.Rack.ID, err))
	}

	var inProgress []string

	for idx := range pvcs {
		pvc := &pvcs[idx]

		volume := getPVCVolumeConfig(&rackState.Rack.Storage, pvc.Annotations[storageVolumeAnnotationKey])
		if volume == nil || volume.Source.PersistentVolume == nil || pvc.DeletionTimestamp != nil {
			continue
		}

		desired := volume.Source.PersistentVolume.Size

		requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		if requested.Cmp(desired) < 0 {
			if err := r.expandPVC(ctx, rackState, pvc, volume, desired); err != nil {
				if errors.Is(err, errPodNotReadyForExpansion) {
					inProgress = append(inProgress, pvc.Name)
					continue
				}

				return found, common.ReconcileError(err)
			}
		}

		capacity := pvc.Status.Capacity[corev1.ResourceStorage]
		if capacity.Cmp(desired) < 0 {
			if reason := getPVCResizeFailure(pvc); reason != "" {
				r.Recorder.Eventf(
					r.aeroCluster, corev1.EventTypeWarning, "VolumeExpansionFailed",
					"[rack-%d] Expansion of PVC %s to %s is failing: %s",
					rackState.Rack.ID, utils.GetNamespacedNameString(pvc), desired.String(), reason,
				)
			}

			inProgress = append(inProgress, pvc.Name)

			continue
		}

		// A resize that failed and was reverted in the spec is not waited for: the pod stays marked and is
		// restarted if the resize completes later.
		requested = pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		if capacity.Cmp(requested) < 0 {
			continue
		}

		// The capacity is reported before the node sees the new size: keep requeuing, nothing else
		// triggers a reconcile when the device grows.
		pending, err := r.isDeviceGrowthPending(ctx, rackState, pvc)
		if err != nil {
			return found, common.ReconcileError(err)
		}

		if pending {
			inProgress = append(inProgress, pvc.Name)
		}
	}

	if len(inProgress) > 0 {
		r.Log.Info("Waiting for PVC expansion to complete", "rackID", rackState.Rack.ID, "pvcs", inProgress)

		return found, common.ReconcileRequeueAfter(volumeExpansionRequeueInterval)
	}

	return found, common.ReconcileSuccess()
}

// expandPVC patches the PVC storage request. For a block device used by asd, it first marks the pod for a
// warm restart, and records the current device size on the PVC in the same patch as the new request.
func (r *SingleClusterReconciler) expandPVC(
	ctx context.Context, rackState *RackState, pvc *corev1.PersistentVolumeClaim, volume *asdbv1.VolumeSpec,
	desired resource.Quantity,
) error {
	var (
		markedPod *corev1.Pod
		initState *volumeExpansionInit
	)

	if isASDBlockVolume(volume) {
		podName := strings.TrimPrefix(pvc.Name, volume.Name+"-")

		pod, err := r.getRunningASDPod(ctx, podName)
		if err != nil {
			return err
		}

		if _, pending := pvc.Annotations[volumeExpansionInitAnnotation]; !pending {
			// An earlier expansion not yet initialized keeps its smaller offset.
			if initState, err = r.measureBlockDevice(pod, volume.Aerospike.Path); err != nil {
				return err
			}
		}

		if markedPod, err = r.markPodForVolumeExpansionRestart(ctx, pod); err != nil {
			return err
		}
	}

	r.Log.Info("Expanding PVC", "pvc", utils.GetNamespacedName(pvc), "size", desired.String())

	patch := client.MergeFrom(pvc.DeepCopy())

	if pvc.Spec.Resources.Requests == nil {
		pvc.Spec.Resources.Requests = corev1.ResourceList{}
	}

	pvc.Spec.Resources.Requests[corev1.ResourceStorage] = desired

	if initState != nil {
		raw, err := json.Marshal(initState)
		if err != nil {
			return fmt.Errorf("encode volume expansion init state: %w", err)
		}

		if pvc.Annotations == nil {
			pvc.Annotations = map[string]string{}
		}

		pvc.Annotations[volumeExpansionInitAnnotation] = string(raw)
	}

	if err := r.Patch(ctx, pvc, patch); err != nil {
		// Nothing grew: drop the mark set above, or the pod would get a needless warm restart.
		if markedPod != nil {
			if clearErr := r.clearVolumeExpansionRestartMark(ctx, markedPod); clearErr != nil {
				r.Log.Error(clearErr, "Failed to clear volume expansion mark", "pod", utils.GetNamespacedName(markedPod))
			}
		}

		// The API server refuses the expansion when the StorageClass does not allow it.
		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeWarning, "VolumeExpansionFailed",
			"[rack-%d] Cannot expand PVC %s to %s: %v",
			rackState.Rack.ID, utils.GetNamespacedNameString(pvc), desired.String(), err,
		)

		return fmt.Errorf("expand PVC %s to %s: %w", utils.GetNamespacedNameString(pvc), desired.String(), err)
	}

	r.Recorder.Eventf(
		r.aeroCluster, corev1.EventTypeNormal, "VolumeExpansionStarted",
		"[rack-%d] Expanding PVC %s to %s",
		rackState.Rack.ID, utils.GetNamespacedNameString(pvc), desired.String(),
	)

	return nil
}

func isASDBlockVolume(volume *asdbv1.VolumeSpec) bool {
	return volume.Source.PersistentVolume != nil &&
		volume.Source.PersistentVolume.VolumeMode == corev1.PersistentVolumeBlock && volume.Aerospike != nil
}

// getRunningASDPod returns the pod when its aerospike-server container is running, or
// errPodNotReadyForExpansion.
func (r *SingleClusterReconciler) getRunningASDPod(ctx context.Context, podName string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: r.aeroCluster.Namespace, Name: podName}, pod); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, errPodNotReadyForExpansion
		}

		return nil, fmt.Errorf("get Pod %s: %w", podName, err)
	}

	if asdContainerStartedAt(pod) == "" {
		return nil, errPodNotReadyForExpansion
	}

	return pod, nil
}

// asdContainerStartedAt returns when the running aerospike-server container started, or "" when it is not
// running.
func asdContainerStartedAt(pod *corev1.Pod) string {
	for idx := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[idx]
		if status.Name == asdbv1.AerospikeServerContainerName && status.State.Running != nil {
			return status.State.Running.StartedAt.UTC().Format("2006-01-02T15:04:05Z")
		}
	}

	return ""
}

func (r *SingleClusterReconciler) measureBlockDevice(pod *corev1.Pod, path string) (*volumeExpansionInit, error) {
	size, err := r.blockDeviceSize(pod, path)
	if err != nil {
		return nil, err
	}

	return &volumeExpansionInit{
		Offset:             size,
		PodUID:             string(pod.UID),
		ContainerStartedAt: asdContainerStartedAt(pod),
	}, nil
}

// blockDeviceSize returns the size in bytes of the block device at path, as seen inside the pod.
func (r *SingleClusterReconciler) blockDeviceSize(pod *corev1.Pod, path string) (int64, error) {
	stdout, stderr, err := podExec(r, utils.GetNamespacedName(pod), []string{"blockdev", "--getsize64", path})
	if err != nil {
		return 0, fmt.Errorf("read size of %s in Pod %s: stderr=%q: %w",
			path, utils.GetNamespacedNameString(pod), stderr, err)
	}

	size, err := strconv.ParseInt(strings.TrimSpace(stdout), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse size of %s in Pod %s from %q: %w",
			path, utils.GetNamespacedNameString(pod), stdout, err)
	}

	return size, nil
}

// markPodForVolumeExpansionRestart marks the pod and returns it, or returns nil when it was already marked
// by an earlier expansion.
func (r *SingleClusterReconciler) markPodForVolumeExpansionRestart(
	ctx context.Context, pod *corev1.Pod,
) (*corev1.Pod, error) {
	if _, ok := pod.Annotations[volumeExpansionRestartAnnotation]; ok {
		return nil, nil
	}

	patch := client.MergeFrom(pod.DeepCopy())

	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}

	pod.Annotations[volumeExpansionRestartAnnotation] = "true"

	if err := r.Patch(ctx, pod, patch); err != nil {
		return nil, fmt.Errorf("mark Pod %s for warm restart after volume expansion: %w",
			utils.GetNamespacedNameString(pod), err)
	}

	return pod, nil
}

func (r *SingleClusterReconciler) clearVolumeExpansionRestartMark(ctx context.Context, pod *corev1.Pod) error {
	if _, ok := pod.Annotations[volumeExpansionRestartAnnotation]; !ok {
		return nil
	}

	patch := client.MergeFrom(pod.DeepCopy())
	delete(pod.Annotations, volumeExpansionRestartAnnotation)

	if err := r.Patch(ctx, pod, patch); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("clear volume expansion mark on Pod %s: %w", utils.GetNamespacedNameString(pod), err)
	}

	return nil
}

// isVolumeExpansionRestartNeeded reports whether the pod is marked for a warm restart and every PVC of the
// pod has grown, both in its status and as a device inside the pod. A CSI driver can report the new
// capacity before the node sees it, and asd would then restart at the old size.
func (r *SingleClusterReconciler) isVolumeExpansionRestartNeeded(
	ctx context.Context, rackState *RackState, pod *corev1.Pod,
) (bool, error) {
	if _, ok := pod.Annotations[volumeExpansionRestartAnnotation]; !ok {
		return false, nil
	}

	pvcs, err := r.getPodsPVCList(ctx, []string{pod.Name}, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return false, fmt.Errorf("list PVCs of Pod %s: %w", utils.GetNamespacedNameString(pod), err)
	}

	for idx := range pvcs {
		pvc := &pvcs[idx]

		requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		capacity := pvc.Status.Capacity[corev1.ResourceStorage]

		if capacity.Cmp(requested) < 0 {
			return false, nil
		}

		grown, err := r.isBlockDeviceGrown(rackState, pod, pvc)
		if err != nil {
			return false, err
		}

		if !grown {
			r.Log.Info("PVC capacity reached but the device has not grown in the pod yet",
				"pvc", utils.GetNamespacedName(pvc), "pod", utils.GetNamespacedName(pod))

			return false, nil
		}
	}

	return true, nil
}

// isBlockDeviceGrown reports whether the device of a PVC pending initialization is larger, inside the pod,
// than when it was measured. PVCs with no pending initialization count as grown.
func (r *SingleClusterReconciler) isBlockDeviceGrown(
	rackState *RackState, pod *corev1.Pod, pvc *corev1.PersistentVolumeClaim,
) (bool, error) {
	state, volume, err := r.pendingExpansionInit(rackState, pvc)
	if err != nil || state == nil {
		return state == nil && err == nil, err
	}

	size, err := r.blockDeviceSize(pod, volume.Aerospike.Path)
	if err != nil {
		return false, err
	}

	return size > state.Offset, nil
}

// isDeviceGrowthPending reports whether a block PVC pending initialization is still at its old size in its
// running pod. A pod that is not running cannot be checked and is not waited for.
func (r *SingleClusterReconciler) isDeviceGrowthPending(
	ctx context.Context, rackState *RackState, pvc *corev1.PersistentVolumeClaim,
) (bool, error) {
	state, volume, err := r.pendingExpansionInit(rackState, pvc)
	if err != nil || state == nil {
		return false, err
	}

	pod, err := r.getRunningASDPod(ctx, strings.TrimPrefix(pvc.Name, volume.Name+"-"))
	if err != nil {
		if errors.Is(err, errPodNotReadyForExpansion) {
			return false, nil
		}

		return false, err
	}

	size, err := r.blockDeviceSize(pod, volume.Aerospike.Path)
	if err != nil {
		return false, err
	}

	if size <= state.Offset {
		r.Log.Info("PVC capacity reached but the device has not grown in the pod yet",
			"pvc", utils.GetNamespacedName(pvc), "pod", utils.GetNamespacedName(pod))

		return true, nil
	}

	return false, nil
}

// pendingExpansionInit returns the init state recorded on a block PVC, or nil when there is none.
func (r *SingleClusterReconciler) pendingExpansionInit(
	rackState *RackState, pvc *corev1.PersistentVolumeClaim,
) (*volumeExpansionInit, *asdbv1.VolumeSpec, error) {
	raw, ok := pvc.Annotations[volumeExpansionInitAnnotation]
	if !ok {
		return nil, nil, nil
	}

	volume := getPVCVolumeConfig(&rackState.Rack.Storage, pvc.Annotations[storageVolumeAnnotationKey])
	if volume == nil || !isASDBlockVolume(volume) {
		return nil, nil, nil
	}

	state := &volumeExpansionInit{}
	if err := json.Unmarshal([]byte(raw), state); err != nil {
		return nil, nil, fmt.Errorf("decode %s on PVC %s: %w",
			volumeExpansionInitAnnotation, utils.GetNamespacedNameString(pvc), err)
	}

	return state, volume, nil
}

// initExpandedVolumes zeroes the added range of every grown block device of the pod, right before asd is
// restarted on it. A range is zeroed only while the aerospike-server container that was running at
// measurement time is still running: asd has then never read past the old size. The annotation is
// removed once done, so a later reconcile never zeroes a range asd already uses.
func (r *SingleClusterReconciler) initExpandedVolumes(
	ctx context.Context, rackState *RackState, pod *corev1.Pod,
) error {
	pvcs, err := r.getPodsPVCList(ctx, []string{pod.Name}, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return fmt.Errorf("list PVCs of Pod %s: %w", utils.GetNamespacedNameString(pod), err)
	}

	for idx := range pvcs {
		pvc := &pvcs[idx]

		state, volume, err := r.pendingExpansionInit(rackState, pvc)
		if err != nil {
			return err
		}

		if state == nil {
			continue
		}

		if string(pod.UID) != state.PodUID || asdContainerStartedAt(pod) != state.ContainerStartedAt {
			r.Recorder.Eventf(
				r.aeroCluster, corev1.EventTypeWarning, "VolumeExpansionInitSkipped",
				"[rack-%d] Added range of PVC %s from offset %d not initialized: aerospike-server restarted "+
					"on the grown device before it could be zeroed",
				rackState.Rack.ID, utils.GetNamespacedNameString(pvc), state.Offset,
			)
		} else {
			zeroed, err := r.zeroAddedRange(pod, volume.Aerospike.Path, state.Offset)
			if err != nil {
				return err
			}

			if !zeroed {
				// Restart for another reason before the device grew: keep the state for the next restart.
				continue
			}
		}

		if err := r.clearExpansionInit(ctx, pvc); err != nil {
			return err
		}
	}

	return nil
}

// zeroRangeScript zeroes $3 bytes of device $1 from byte $2. Zeroout, never a plain discard: a discard does
// not guarantee that later reads return zeros. dd covers server images built without util-linux.
const zeroRangeScript = `if command -v blkdiscard >/dev/null 2>&1; then
  exec blkdiscard --zeroout --offset "$2" --length "$3" "$1"
fi
exec dd if=/dev/zero of="$1" bs=8M seek="$2" count="$3" oflag=seek_bytes iflag=count_bytes conv=notrunc,fsync status=none`

// zeroAddedRange zeroes the device from offset to its end, and returns false when it has not grown yet.
func (r *SingleClusterReconciler) zeroAddedRange(pod *corev1.Pod, path string, offset int64) (bool, error) {
	size, err := r.blockDeviceSize(pod, path)
	if err != nil {
		return false, err
	}

	if size <= offset {
		return false, nil
	}

	cmd := []string{
		"sh", "-c", zeroRangeScript, "zero-range", path,
		strconv.FormatInt(offset, 10), strconv.FormatInt(size-offset, 10),
	}

	r.Log.Info("Zeroing added range of expanded device",
		"pod", utils.GetNamespacedName(pod), "device", path, "offset", offset, "length", size-offset)

	if stdout, stderr, err := podExec(r, utils.GetNamespacedName(pod), cmd); err != nil {
		return false, fmt.Errorf("zero %s from %d in Pod %s: stdout=%q stderr=%q: %w",
			path, offset, utils.GetNamespacedNameString(pod), stdout, stderr, err)
	}

	return true, nil
}

func (r *SingleClusterReconciler) clearExpansionInit(ctx context.Context, pvc *corev1.PersistentVolumeClaim) error {
	patch := client.MergeFrom(pvc.DeepCopy())
	delete(pvc.Annotations, volumeExpansionInitAnnotation)

	if err := r.Patch(ctx, pvc, patch); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("clear %s on PVC %s: %w",
			volumeExpansionInitAnnotation, utils.GetNamespacedNameString(pvc), err)
	}

	return nil
}

// getPVCResizeFailure returns why the PVC expansion is failing, or "" when it is not.
func getPVCResizeFailure(pvc *corev1.PersistentVolumeClaim) string {
	if status := pvc.Status.AllocatedResourceStatuses[corev1.ResourceStorage]; status ==
		corev1.PersistentVolumeClaimControllerResizeInfeasible || status == corev1.PersistentVolumeClaimNodeResizeInfeasible {
		return string(status)
	}

	for idx := range pvc.Status.Conditions {
		condition := pvc.Status.Conditions[idx]
		if (condition.Type == corev1.PersistentVolumeClaimControllerResizeError ||
			condition.Type == corev1.PersistentVolumeClaimNodeResizeError) &&
			condition.Status == corev1.ConditionTrue {
			return fmt.Sprintf("%s: %s", condition.Type, condition.Message)
		}
	}

	return ""
}
