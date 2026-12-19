package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	as "github.com/aerospike/aerospike-client-go/v8"
	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/jsonpatch"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	lib "github.com/aerospike/aerospike-management-lib"
	"github.com/aerospike/aerospike-management-lib/asconfig"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RestartType is the type of pod restart to use.
type RestartType int

const (
	// noRestart needed.
	noRestart RestartType = iota

	// noRestartUpdateConf indicates that restart is not needed but conf file has to be updated.
	noRestartUpdateConf

	// podRestart indicates that restart requires a restart of the pod.
	podRestart

	// quickRestart indicates that only Aerospike service can be restarted.
	quickRestart
)

const minInitVersionForOverrideRackID = "2.5.0"

// patchOperationReplace is the JSON patch "replace" operation.
const patchOperationReplace = "replace"

// mergeRestartType generates the updated restart type based on precedence.
// podRestart > quickRestart > noRestartUpdateConf > noRestart
func mergeRestartType(current, incoming RestartType) RestartType {
	if current == podRestart || incoming == podRestart {
		return podRestart
	}

	if current == quickRestart || incoming == quickRestart {
		return quickRestart
	}

	if current == noRestartUpdateConf || incoming == noRestartUpdateConf {
		return noRestartUpdateConf
	}

	return noRestart
}

// Fetching RestartType of all pods, based on the operation being performed.
func (r *SingleClusterReconciler) getRollingRestartTypeMap(
	ctx context.Context, rackState *RackState, ignorablePodNames, serverFailedPodNames sets.Set[string]) (
	restartTypeMap map[string]RestartType, dynamicConfDiffPerPod map[string]asconfig.DynamicConfigMap, err error) {
	var addedNSDevices []string

	restartTypeMap = make(map[string]RestartType)
	dynamicConfDiffPerPod = make(map[string]asconfig.DynamicConfigMap)

	pods, err := r.getOrderedRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"list Pods for rack %d: %w",
			rackState.Rack.ID, err,
		)
	}

	confMap, err := r.getConfigMap(ctx, utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision))
	if err != nil {
		return nil, nil, err
	}

	blockedK8sNodes := sets.NewString(r.aeroCluster.Spec.K8sNodeBlockList...)
	requiredConfHash := confMap.Data[aerospikeConfHashFileName]

	// Fetching all pods requested for on-demand operations.
	onDemandQuickRestarts, onDemandPodRestarts, err := r.podsToRestart(ctx)
	if err != nil {
		return nil, nil, err
	}

	for idx := range pods {
		if ignorablePodNames.Has(pods[idx].Name) {
			continue
		}

		if blockedK8sNodes.Has(pods[idx].Spec.NodeName) {
			r.Log.Info("Pod found in blocked nodes list, will be migrated to a different node",
				"pod", utils.GetNamespacedName(pods[idx]))

			restartTypeMap[pods[idx].Name] = podRestart

			continue
		}

		podStatus := r.aeroCluster.Status.Pods[pods[idx].Name]
		if podStatus.AerospikeConfigHash != requiredConfHash {
			specToStatusDiffs, schemaVersion, err := r.configDiff(rackState, pods[idx])
			if err != nil {
				return nil, nil, err
			}

			if len(specToStatusDiffs) != 0 {
				enableRackIDOverride := asdbv1.GetBool(r.aeroCluster.Spec.EnableRackIDOverride)

				const rackIDSuffix = ".rack-id"

				for key := range specToStatusDiffs {
					// To update in-memory namespace data-size, we need to restart the pod.
					// Just a warm restart is not enough.
					// https://support.aerospike.com/s/article/How-to-change-data-size-config-in-a-running-cluster
					if strings.HasSuffix(key, ".storage-engine.data-size") {
						restartTypeMap[pods[idx].Name] = mergeRestartType(restartTypeMap[pods[idx].Name], podRestart)

						break
					}

					// Skip rack-id change for dynamic rack-id enabled clusters.
					if enableRackIDOverride && strings.HasSuffix(key, rackIDSuffix) {
						delete(specToStatusDiffs, key)
					}
				}

				if restartTypeMap[pods[idx].Name] == podRestart {
					continue
				}

				// If EnableDynamicConfigUpdate is set and dynamic config command exec partially failed in previous try
				// then skip dynamic config update and fall back to rolling restart.
				// Continue with dynamic config update in case of Failed DynamicConfigUpdateStatus
				if asdbv1.GetBool(r.aeroCluster.Spec.EnableDynamicConfigUpdate) &&
					podStatus.DynamicConfigUpdateStatus != asdbv1.PartiallyFailed &&
					isAllDynamicConfig(r.Log, specToStatusDiffs, schemaVersion) {
					dynamicConfDiffPerPod[pods[idx].Name] = specToStatusDiffs
				}
			}

			if addedNSDevices == nil {
				// Fetching all block devices that have been added in namespaces.
				addedNSDevices, err = r.getNSAddedDevices(ctx, rackState)
				if err != nil {
					return nil, nil, err
				}
			}
		}

		restartType, err := r.getRollingRestartTypePod(ctx, rackState, pods[idx], confMap, addedNSDevices,
			len(dynamicConfDiffPerPod[pods[idx].Name]) > 0, onDemandQuickRestarts, onDemandPodRestarts)
		if err != nil {
			return nil, nil, err
		}

		// Any config change on a server-failed pod must become a full pod
		// restart. The server process is down, so quickRestart cannot bring it
		// back and noRestartUpdateConf (asinfo) cannot reach it either. Both
		// are escalated to podRestart so the pod is always restarted when there
		// is work to do, regardless of the change type.
		if restartType != noRestart && serverFailedPodNames.Has(pods[idx].Name) {
			restartType = podRestart
		}

		restartTypeMap[pods[idx].Name] = restartType
	}

	return restartTypeMap, dynamicConfDiffPerPod, nil
}

func (r *SingleClusterReconciler) getRollingRestartTypePod(
	ctx context.Context, rackState *RackState, pod *corev1.Pod, confMap *corev1.ConfigMap,
	addedNSDevices []string, onlyDynamicConfigChange bool,
	onDemandQuickRestarts, onDemandPodRestarts sets.Set[string],
) (RestartType, error) {
	restartType := noRestart

	// AerospikeConfig nil means status not updated yet
	if r.IsStatusEmpty() {
		return restartType, nil
	}

	requiredConfHash := confMap.Data[aerospikeConfHashFileName]
	requiredNetworkPolicyHash := confMap.Data[networkPolicyHashFileName]
	requiredPodSpecHash := confMap.Data[podSpecHashFileName]

	podStatus := r.aeroCluster.Status.Pods[pod.Name]

	// Check if aerospikeConfig is updated
	if podStatus.AerospikeConfigHash != requiredConfHash {
		podRestartType := quickRestart
		// checking if volumes added in namespace is part of dirtyVolumes.
		// if yes, then podRestart is needed.
		if len(addedNSDevices) > 0 {
			podRestartType = r.handleNSOrDeviceAddition(addedNSDevices, pod.Name)
		} else if onlyDynamicConfigChange {
			// If only dynamic config change is there, then we can update config dynamically.
			podRestartType = noRestartUpdateConf
		}

		restartType = mergeRestartType(restartType, podRestartType)

		r.Log.Info(
			"AerospikeConfig changed. Need rolling restart or update config dynamically",
			"requiredHash", requiredConfHash,
			"currentHash", podStatus.AerospikeConfigHash,
		)
	}

	// Check if networkPolicy is updated
	if podStatus.NetworkPolicyHash != requiredNetworkPolicyHash {
		restartType = mergeRestartType(restartType, quickRestart)

		r.Log.Info(
			"Aerospike network policy changed. Need rolling restart",
			"requiredHash", requiredNetworkPolicyHash,
			"currentHash", podStatus.NetworkPolicyHash,
		)
	}

	// Check if podSpec is updated
	if podStatus.PodSpecHash != requiredPodSpecHash {
		restartType = mergeRestartType(restartType, podRestart)

		r.Log.Info(
			"Aerospike Pod spec changed. Need rolling restart",
			"requiredHash", requiredPodSpecHash,
			"currentHash", podStatus.PodSpecHash,
		)
	}

	podSpecUpdated, err := r.isAnyPodSpecUpdated(ctx, rackState, pod)
	if err != nil {
		return restartType, fmt.Errorf("check Pod %s spec update state: %w",
			utils.GetNamespacedNameString(pod), err)
	}

	if podSpecUpdated {
		restartType = mergeRestartType(restartType, podRestart)

		r.Log.Info("Aerospike Pod ports changed. Need rolling restart")
	}

	// Check if rack storage is updated
	if r.isRackStorageUpdatedInAeroCluster(rackState, pod) {
		restartType = mergeRestartType(restartType, podRestart)

		r.Log.Info("Aerospike rack storage changed. Need rolling restart")
	}

	// Check if the --preview args are updated.
	desiredPreviewArgs := previewFeaturesArgs(r.aeroCluster.Spec.PreviewFeatures)
	if isPreviewFeaturesUpdated(desiredPreviewArgs, pod) {
		restartType = mergeRestartType(restartType, podRestart)

		r.Log.Info(
			"Preview features changed. Need rolling restart",
			"previewFeatures", r.aeroCluster.Spec.PreviewFeatures,
			"requiredArgs", desiredPreviewArgs,
		)
	}

	volumeExpanded, err := r.isVolumeExpansionRestartNeeded(ctx, rackState, pod)
	if err != nil {
		return restartType, err
	}

	if volumeExpanded {
		restartType = mergeRestartType(restartType, quickRestart)

		r.Log.Info("Block volume expanded. Need warm restart", "pod", utils.GetNamespacedName(pod))
	}

	if opType := r.onDemandOperationType(pod.Name, onDemandQuickRestarts, onDemandPodRestarts); opType != noRestart {
		restartType = mergeRestartType(restartType, opType)

		r.Log.Info("Pod warm/cold restart requested. Need rolling restart",
			"pod", utils.GetNamespacedName(pod), "operation", opType, "restartType", restartType)
	}

	// Check if EnableRackIDOverride in spec differs from RackIDOverridden in pod status
	// The restart type depends on the init container version:
	// - If the init container version is older than minInitVersionForOverrideRackID, a full pod
	//   restart (podRestart) is required because older init containers don't support dynamic rack ID
	//   changes.
	// - If the init container version is at or above minInitVersionForOverrideRackID, a quick restart
	//   (quickRestart) is sufficient.
	specEnableRackIDOverride := asdbv1.GetBool(r.aeroCluster.Spec.EnableRackIDOverride)

	podStatusRackIDOverridden := podStatus.RackIDOverridden
	if specEnableRackIDOverride != podStatusRackIDOverridden {
		version, err := asdbv1.GetImageVersion(podStatus.InitImage)
		if err != nil {
			return restartType, err
		}

		val, err := lib.CompareVersions(version, minInitVersionForOverrideRackID)
		if err != nil {
			return restartType, err
		}

		if val < 0 {
			r.Log.Info(
				"Init container version is older than minimum required for enableRackIDOverride support, full Pod restart needed",
				"initImageVersion", version,
				"minRequiredVersion", minInitVersionForOverrideRackID)

			restartType = mergeRestartType(restartType, podRestart)
		} else {
			restartType = mergeRestartType(restartType, quickRestart)
		}

		r.Log.Info(
			"EnableRackIDOverride changed. Need rolling restart",
			"enableRackIDOverride", specEnableRackIDOverride,
			"rackIDOverridden", podStatusRackIDOverridden,
		)
	}

	// Fallback to rolling restart in case of partial failure to recover with the desired Aerospike config
	if podStatus.DynamicConfigUpdateStatus == asdbv1.PartiallyFailed {
		restartType = mergeRestartType(restartType, quickRestart)

		r.Log.Info(
			"DynamicConfigUpdateStatus is PartiallyFailed. Need quick restart",
			"pod", utils.GetNamespacedName(pod),
		)
	}

	return restartType, nil
}

func (r *SingleClusterReconciler) rollingRestartPods(
	ctx context.Context,
	rackState *RackState, podsToRestart []*corev1.Pod, ignorablePodNames sets.Set[string],
	restartTypeMap map[string]RestartType,
) common.ReconcileResult {
	failedPods, failedWithinGracePeriodPods, activePods := getServerFailedAndActivePods(podsToRestart, true)

	// Failed pods are always restarted as failure recovery regardless of the outer operation
	// (upgrade, k8sNodeBlockList, planned rolling restart) — they failed for an unknown reason,
	// and their local disk data must be protected.
	if len(failedPods) != 0 {
		r.Log.Info("Restart failed Pods", "pods", getPodNames(failedPods))

		if res := r.restartPods(ctx, rackState, failedPods, restartTypeMap, true); !res.IsSuccess {
			return res
		}
	}

	// Here activePods should be those pods where the server pod is running, irrespective of sidecars status.
	// ignorablePodNames should only have those pods where the server container is failing
	if len(activePods) != 0 {
		r.Log.Info("Restart active Pods", "pods", getPodNames(activePods))

		migrateFillDelay, drainBeforeStability, err := r.mfdDelayForRestart(rackState, podsToRestart, restartTypeMap)
		if err != nil {
			return common.ReconcileError(fmt.Errorf(
				"resolve migrate-fill-delay for rack %d: %w", rackState.Rack.ID, err))
		}

		r.Log.Info("Adjust migrate-fill-delay for Pod restart", "migrateFillDelay", migrateFillDelay)

		if res := r.waitForMultipleNodesSafeStopReady(ctx, activePods, ignorablePodNames,
			migrateFillDelay, drainBeforeStability); !res.IsSuccess {
			return res
		}

		// Active pods are healthy — any restart of them is a planned operation.
		if res := r.restartPods(ctx, rackState, activePods, restartTypeMap, false); !res.IsSuccess {
			return res
		}
		// No explicit MFD reset here: for subsequent batches, waitForMultipleNodesSafeStopReady
		// raises/restores MFD before the next quiesce. For the last batch, reconciler.go resets
		// it to configMFD after all racks are processed within the same reconcile.
	}

	if len(failedWithinGracePeriodPods) != 0 {
		r.Log.Info(
			"Pods are in failed state but within grace period, will not delete",
			"pods", getPodNames(failedWithinGracePeriodPods),
		)

		return common.ReconcileRequeueAfter(asdbv1.RequeueIntervalSeconds10)
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) restartASDOrUpdateAerospikeConf(podName string,
	operation RestartType) error {
	rackID, rackRevision, err := utils.GetRackIDAndRevisionFromPodName(r.aeroCluster.Name, podName)
	if err != nil {
		return fmt.Errorf(
			"get rack ID for Pod %s: %w", utils.NamespacedName(r.aeroCluster.Namespace, podName), err,
		)
	}

	podNamespacedName := types.NamespacedName{
		Name:      podName,
		Namespace: r.aeroCluster.Namespace,
	}

	cmName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster, utils.GetRackIdentifier(rackID, rackRevision))
	initBinary := "/etc/aerospike/akoinit"

	var subCommand string

	switch operation {
	case noRestart, podRestart:
		return fmt.Errorf("invalid operation for akoinit")
	case quickRestart:
		subCommand = "quick-restart"
	case noRestartUpdateConf:
		subCommand = "update-conf"
	}

	cmd := []string{
		initBinary,
		subCommand,
		"--cm-name",
		cmName.Name,
		"--cm-namespace",
		cmName.Namespace,
	}

	// Quick restart attempt should not take significant time.
	// Therefore, it's ok to block the operator on the quick restart attempt.
	stdout, stderr, err := utils.Exec(
		podNamespacedName, asdbv1.AerospikeServerContainerName, cmd, r.KubeClient,
		r.KubeConfig,
	)
	if err != nil {
		if strings.Contains(err.Error(), initBinary+": no such file or directory") {
			cmd := []string{
				"bash",
				"/etc/aerospike/refresh-cmap-restart-asd.sh",
				cmName.Namespace,
				cmName.Name,
			}

			// Quick restart attempt should not take significant time.
			// Therefore, it's ok to block the operator on the quick restart attempt.
			stdout, stderr, err = utils.Exec(
				podNamespacedName, asdbv1.AerospikeServerContainerName, cmd, r.KubeClient,
				r.KubeConfig,
			)
			if err != nil {
				return fmt.Errorf(
					"warm restart Pod %s via /etc/aerospike/refresh-cmap-restart-asd.sh: "+
						"stdout=%q stderr=%q: %w",
					utils.NamespacedName(podNamespacedName.Namespace, podNamespacedName.Name),
					stdout, stderr, err,
				)
			}
		} else {
			return fmt.Errorf(
				"exec on Pod %s: %s %s: stdout=%q stderr=%q: %w",
				utils.NamespacedName(podNamespacedName.Namespace, podNamespacedName.Name),
				initBinary, subCommand,
				stdout, stderr, err,
			)
		}
	}

	if subCommand == "quick-restart" {
		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeNormal, "PodWarmRestarted",
			"[rack-%d] Warm restarted Pod %s",
			rackID, utils.NamespacedName(podNamespacedName.Namespace, podNamespacedName.Name),
		)
		r.Log.V(1).Info("Pod warm restarted", "pod",
			utils.NewNamespacedName(podNamespacedName.Namespace, podNamespacedName.Name))
	} else {
		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeNormal, "PodConfUpdated",
			"[rack-%d] Updated config for Pod %s",
			rackID, utils.NamespacedName(podNamespacedName.Namespace, podNamespacedName.Name),
		)
		r.Log.V(1).Info("Pod conf updated", "pod",
			utils.NewNamespacedName(podNamespacedName.Namespace, podNamespacedName.Name))
	}

	return nil
}

func (r *SingleClusterReconciler) restartPods(
	ctx context.Context,
	rackState *RackState, podsToRestart []*corev1.Pod, restartTypeMap map[string]RestartType,
	isFailureRecovery bool,
) common.ReconcileResult {
	// For each block volume removed from a namespace, pod status dirtyVolumes is appended with that volume name.
	// For each file removed from a namespace, it is deleted right away.
	if err := r.handleNSOrDeviceRemoval(ctx, rackState, podsToRestart); err != nil {
		return common.ReconcileError(err)
	}

	// Skip checkpoint for failed pods. The server container is not running so the info port is unreachable.
	if !isFailureRecovery {
		checkpointPods := podsWithRestartType(podsToRestart, restartTypeMap, podRestart)

		// Trigger and wait for index checkpoint once for the whole batch of podRestart pods,
		// before any of them are touched.
		if result := r.triggerIndexCheckpointSave(ctx, checkpointPods, rackState); !result.IsSuccess {
			return result
		}
	}

	restartedPods := make([]*corev1.Pod, 0, len(podsToRestart))
	restartedPodNames := make([]string, 0, len(podsToRestart))
	restartedASDPodNames := make([]string, 0, len(podsToRestart))
	trigger := podRestartTrigger(isFailureRecovery)

	for idx := range podsToRestart {
		pod := podsToRestart[idx]
		// Check if this pod needs restart
		restartType := restartTypeMap[pod.Name]

		// asd may cold start after either restart type: zero the added range of expanded devices first.
		if restartType == quickRestart || restartType == podRestart {
			if err := r.initExpandedVolumes(ctx, rackState, pod); err != nil {
				return common.ReconcileError(err)
			}
		}

		switch restartType {
		case quickRestart:
			// We assume that the pod server image supports pod warm restart.
			if err := r.restartASDOrUpdateAerospikeConf(pod.Name, quickRestart); err != nil {
				return common.ReconcileError(fmt.Errorf(
					"warm restart Pod %s: %w",
					utils.NamespacedName(r.aeroCluster.Namespace, pod.Name), err,
				))
			}

			if err := r.clearVolumeExpansionRestartMark(ctx, pod); err != nil {
				return common.ReconcileError(err)
			}

			restartedASDPodNames = append(restartedASDPodNames, pod.Name)
		case podRestart:
			if err := r.deletePodWithLocalPVCs(ctx, rackState, pod, isFailureRecovery); err != nil {
				return common.ReconcileError(err)
			}

			restartedPods = append(restartedPods, pod)
			restartedPodNames = append(restartedPodNames, pod.Name)

			r.Log.V(1).Info("Pod deleted", "pod", utils.GetNamespacedName(pod))
		case noRestart, noRestartUpdateConf:
			// No action needed for these restart types
		}

		r.incPodRestartMetric(restartType, trigger)
	}

	if err := r.updateOperationStatus(ctx, restartedASDPodNames, restartedPodNames); err != nil {
		return common.ReconcileError(err)
	}

	if len(restartedPods) > 0 {
		if result := r.ensurePodsRunningAndReady(ctx, restartedPods); !result.IsSuccess {
			return result
		}
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) updateAerospikeConfInPod(podName string) error {
	r.Log.Info("Updating aerospike config file in Pod", "pod", utils.NewNamespacedName(r.aeroCluster.Namespace, podName))

	if err := r.restartASDOrUpdateAerospikeConf(podName, noRestartUpdateConf); err != nil {
		return err
	}

	r.Log.V(1).Info("Updated aerospike config file in Pod", "pod",
		utils.NewNamespacedName(r.aeroCluster.Namespace, podName))

	return nil
}

func (r *SingleClusterReconciler) ensurePodsRunningAndReady(
	ctx context.Context, podsToCheck []*corev1.Pod) common.ReconcileResult {
	podNames := getPodNames(podsToCheck)
	readyPods := map[string]bool{}
	ignoreSidecar := asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure)

	const (
		maxRetries    = 6
		retryInterval = time.Second * 10
	)

	for i := 0; i < maxRetries; i++ {
		r.Log.V(1).Info("Waiting for Pods to be ready after delete", "pods", podNames)

		for _, pod := range podsToCheck {
			if readyPods[pod.Name] {
				continue
			}

			r.Log.V(1).Info(
				"Waiting for Pod to be ready", "pod", utils.GetNamespacedName(pod),
				"status", pod.Status.Phase, "deletionTimestamp",
				pod.DeletionTimestamp,
			)

			updatedPod := &corev1.Pod{}
			podName := types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}

			if err := r.Get(ctx, podName, updatedPod); err != nil {
				return common.ReconcileError(err)
			}

			if err := utils.CheckPodFailed(updatedPod); err != nil {
				// When IgnoreSidecarFailure is set and the Aerospike server
				// container is still running, the failure is sidecar-only — skip it.
				if ignoreSidecar && utils.IsAerospikeServerReady(updatedPod) {
					r.Log.Info("Pod has sidecar failure, ignoring per IgnoreSidecarFailure",
						"pod", utils.GetNamespacedName(updatedPod), "reason", err.Error())
				} else {
					return common.ReconcileError(err)
				}
			}

			// Consider a pod "ready" when it is fully ready, or — if
			// IgnoreSidecarFailure is set — when just the server container is running.
			podReady := utils.IsPodRunningAndReady(updatedPod) ||
				(ignoreSidecar && utils.IsAerospikeServerReady(updatedPod))

			if !podReady {
				break
			}

			readyPods[pod.Name] = true

			r.Log.Info("Pod is restarted", "pod", utils.GetNamespacedName(updatedPod))
			r.Recorder.Eventf(
				r.aeroCluster, corev1.EventTypeNormal, "PodRestarted",
				"[rack-%s] Restarted Pod %s",
				pod.Labels[asdbv1.AerospikeRackIDLabel], utils.GetNamespacedNameString(pod),
			)
		}

		if len(readyPods) == len(podsToCheck) {
			r.Log.Info(
				"Pods are running and ready", "pods",
				podNames,
			)

			return common.ReconcileSuccess()
		}

		time.Sleep(retryInterval)
	}

	r.Log.Info(
		"Timed out waiting for Pods to come up", "pods",
		podNames,
	)

	return common.ReconcileRequeueAfter(asdbv1.RequeueIntervalSeconds10)
}

// getServerFailedAndActivePods classifies pods by the health of the Aerospike
// server container only. Sidecar failures are intentionally ignored: a pod
// whose server is running but has a crashing sidecar is classified as active.
// This ensures sidecar-failed pods are not incorrectly skipped during safety
// checks or treated as server-down pods in rolling-restart and upgrade loops.
func getServerFailedAndActivePods(
	pods []*corev1.Pod, withGracePeriod bool) (failedPods, failedWithinGracePeriodPods, activePods []*corev1.Pod,
) {
	for idx := range pods {
		pod := pods[idx]

		podState := utils.CheckServerFailedWithGrace(pod, withGracePeriod)

		switch podState.State {
		case utils.PodHealthy:
			activePods = append(activePods, pod)
		case utils.PodFailedInGrace:
			failedWithinGracePeriodPods = append(failedWithinGracePeriodPods, pod)
		case utils.PodFailed:
			failedPods = append(failedPods, pod)
		}
	}

	return failedPods, failedWithinGracePeriodPods, activePods
}

// podsWithRestartType returns the subset of pods whose restart type in
// restartTypeMap equals restartType.
func podsWithRestartType(pods []*corev1.Pod, restartTypeMap map[string]RestartType,
	restartType RestartType) []*corev1.Pod {
	filtered := make([]*corev1.Pod, 0, len(pods))

	for idx := range pods {
		if restartTypeMap[pods[idx].Name] == restartType {
			filtered = append(filtered, pods[idx])
		}
	}

	return filtered
}

// podNamesToSet returns a Set containing the names of the given pods.
func podNamesToSet(pods []*corev1.Pod) sets.Set[string] {
	names := sets.New[string]()
	for idx := range pods {
		names.Insert(pods[idx].Name)
	}

	return names
}

// hasDefinitiveFailure reports whether at least one pod in the list has a failure that is not
// merely Unschedulable. Unschedulable pods are transient — the user may have set a large
// OverrideMigrateFillDelay to tolerate a node being temporarily unavailable. Definitive failures
// (PodFailed phase, CrashLoopBackOff, ImagePullBackOff, etc.) indicate the pod cannot start and
// the MFD override should be reverted.
func (r *SingleClusterReconciler) hasDefinitiveFailure(pods []*corev1.Pod) bool {
	for idx := range pods {
		isUnschedulable, reason := utils.IsPodReasonUnschedulable(pods[idx])
		if isUnschedulable {
			r.Log.V(1).Info("Pod is unschedulable, skipping MFD revert",
				"pod", utils.GetNamespacedName(pods[idx]), "reason", reason)
		} else {
			return true
		}
	}

	return false
}

// getSidecarNotReadyPods returns pods whose Aerospike server container is running
// but the overall pod is not yet ready, indicating one or more sidecars are not ready.
// These pods are distinct from server-failed pods: their Aerospike node is
// reachable and should not skip safety checks or batching during rolling restart.
func getSidecarNotReadyPods(pods []*corev1.Pod) []*corev1.Pod {
	var sidecarFailed []*corev1.Pod

	for idx := range pods {
		pod := pods[idx]
		if !utils.IsPodTerminating(pod) && utils.IsAerospikeServerReady(pod) && !utils.IsPodReady(pod) {
			sidecarFailed = append(sidecarFailed, pod)
		}
	}

	return sidecarFailed
}

func getNonIgnorablePods(pods []*corev1.Pod, ignorablePodNames sets.Set[string],
) []*corev1.Pod {
	nonIgnorablePods := make([]*corev1.Pod, 0, len(pods))

	for idx := range pods {
		pod := pods[idx]
		if ignorablePodNames.Has(pod.Name) {
			continue
		}

		nonIgnorablePods = append(nonIgnorablePods, pod)
	}

	return nonIgnorablePods
}

func (r *SingleClusterReconciler) safelyDeletePodsAndEnsureImageUpdated(
	ctx context.Context,
	rackState *RackState, podsToUpdate []*corev1.Pod, ignorablePodNames sets.Set[string],
) common.ReconcileResult {
	failedPods, failedWithinGracePeriodPods, activePods := getServerFailedAndActivePods(podsToUpdate, true)

	// If already dead node (failed pod) then no need to check node safety, migration
	if len(failedPods) != 0 {
		r.Log.Info("Restart failed Pods with updated container image", "pods", getPodNames(failedPods))

		if res := r.deletePodAndEnsureImageUpdated(ctx, rackState, failedPods, true); !res.IsSuccess {
			return res
		}
	}

	if len(activePods) != 0 {
		r.Log.Info("Restart active Pods with updated container image", "pods", getPodNames(activePods))

		// nil pods: restartTypeMap==nil signals the upgrade path where every pod is a full restart,
		// so mfdDelayForRestart short-circuits immediately without inspecting the pod list.
		migrateFillDelay, drainBeforeStability, err := r.mfdDelayForRestart(rackState, nil, nil)
		if err != nil {
			return common.ReconcileError(err)
		}

		r.Log.Info("Adjust migrate-fill-delay for Pod upgrade", "migrateFillDelay", migrateFillDelay)

		if res := r.waitForMultipleNodesSafeStopReady(ctx, activePods, ignorablePodNames,
			migrateFillDelay, drainBeforeStability); !res.IsSuccess {
			return res
		}

		if res := r.deletePodAndEnsureImageUpdated(ctx, rackState, activePods, false); !res.IsSuccess {
			return res
		}
		// No explicit MFD reset here: for subsequent batches, waitForMultipleNodesSafeStopReady
		// raises/restores MFD before the next quiesce. For the last batch, reconciler.go resets
		// it to configMFD after all racks are processed within the same reconcile.
	}

	if len(failedWithinGracePeriodPods) != 0 {
		r.Log.Info(
			"Pods are in failed state but within grace period, will not delete",
			"pods", getPodNames(failedWithinGracePeriodPods),
		)

		return common.ReconcileRequeueAfter(asdbv1.RequeueIntervalSeconds10)
	}

	return common.ReconcileSuccess()
}

func (r *SingleClusterReconciler) deletePodAndEnsureImageUpdated(
	ctx context.Context,
	rackState *RackState, podsToUpdate []*corev1.Pod, isFailureRecovery bool,
) common.ReconcileResult {
	// For each block volume removed from a namespace, pod status dirtyVolumes is appended with that volume name.
	// For each file removed from a namespace, it is deleted right away.
	if err := r.handleNSOrDeviceRemoval(ctx, rackState, podsToUpdate); err != nil {
		return common.ReconcileError(err)
	}

	// Skip checkpoint for failed pods. The server container is not running so the info port is unreachable.
	if !isFailureRecovery {
		// Trigger and wait for index checkpoint once for the whole batch of podRestart pods,
		// before any of them are touched.
		if result := r.triggerIndexCheckpointSave(ctx, podsToUpdate, rackState); !result.IsSuccess {
			return result
		}
	}

	// Delete pods
	for _, pod := range podsToUpdate {
		if err := r.deletePodWithLocalPVCs(ctx, rackState, pod, isFailureRecovery); err != nil {
			return common.ReconcileError(err)
		}

		r.incPodRestartMetric(podRestart, podRestartTrigger(isFailureRecovery))

		r.Recorder.Eventf(
			r.aeroCluster, corev1.EventTypeNormal, "PodWaitUpdate",
			"[rack-%d] Waiting to update Pod %s",
			rackState.Rack.ID, utils.GetNamespacedNameString(pod),
		)
	}

	return r.ensurePodsImageUpdated(ctx, podsToUpdate)
}

// deletePodWithLocalPVCs deletes a pod, first removing its local PVCs when the rack
// configuration or the pod's placement calls for it.
func (r *SingleClusterReconciler) deletePodWithLocalPVCs(
	ctx context.Context, rackState *RackState, pod *corev1.Pod, isFailureRecovery bool,
) error {
	if r.isLocalPVCDeletionRequired(rackState, pod, isFailureRecovery) {
		if err := r.deleteLocalPVCs(ctx, rackState, pod); err != nil {
			return err
		}
	}

	if err := r.Delete(ctx, pod); err != nil {
		return fmt.Errorf("delete Pod %s: %w", utils.GetNamespacedNameString(pod), err)
	}

	r.Log.V(1).Info("Pod deleted", "pod", utils.GetNamespacedName(pod))

	return nil
}

func (r *SingleClusterReconciler) isLocalPVCDeletionRequired(
	rackState *RackState, pod *corev1.Pod, isFailureRecovery bool,
) bool {
	if isFailureRecovery {
		// During unplanned failure recovery the pod may have failed for any reason (OOM kill, Aerospike
		// crash, container runtime error, etc.). The local disk data is almost certainly intact.
		// Do not delete local PVCs unless the user has explicitly opted in via deleteLocalStorageOnPodRecovery,
		// regardless of the eviction-blocked annotation, node block-list, or deleteLocalStorageOnRestart.
		if asdbv1.GetBool(rackState.Rack.Storage.DeleteLocalStorageOnPodRecovery) {
			r.Log.Info("deleteLocalStorageOnPodRecovery is enabled, deleting local PVCs for failed Pod",
				"pod", utils.GetNamespacedName(pod))

			return true
		}

		// Only log if local storage classes are configured
		if len(rackState.Rack.Storage.LocalStorageClasses) != 0 {
			r.Log.Info("Skipping local PVC deletion for failed Pod", "pod", pod.Name)
		}

		return false
	}

	// Planned restart path — existing logic unchanged.
	if _, hasEvictionBlocked := pod.Annotations[asdbv1.EvictionBlockedAnnotation]; hasEvictionBlocked {
		r.Log.Info("Pod has eviction-blocked annotation, deleting corresponding local PVCs if any",
			"pod", utils.GetNamespacedName(pod))

		return true
	}

	if utils.ContainsString(r.aeroCluster.Spec.K8sNodeBlockList, pod.Spec.NodeName) {
		r.Log.Info("Pod found in blocked nodes list, deleting corresponding local PVCs if any",
			"pod", utils.GetNamespacedName(pod))

		return true
	}

	if asdbv1.GetBool(rackState.Rack.Storage.DeleteLocalStorageOnRestart) {
		r.Log.Info("deleteLocalStorageOnRestart flag is enabled, deleting corresponding local PVCs if any",
			"pod", utils.GetNamespacedName(pod))

		return true
	}

	return false
}

func (r *SingleClusterReconciler) ensurePodsImageUpdated(
	ctx context.Context, podsToCheck []*corev1.Pod) common.ReconcileResult {
	podNames := getPodNames(podsToCheck)
	updatedPods := sets.Set[string]{}
	ignoreSidecar := asdbv1.GetBool(r.aeroCluster.Spec.IgnoreSidecarFailure)

	const (
		maxRetries    = 6
		retryInterval = time.Second * 10
	)

	for i := 0; i < maxRetries; i++ {
		r.Log.V(1).Info(
			"Waiting for Pods to be ready after delete", "pods", podNames,
		)

		for _, pod := range podsToCheck {
			if updatedPods.Has(pod.Name) {
				continue
			}

			r.Log.V(1).Info(
				"Waiting for Pod to be ready", "pod", utils.GetNamespacedName(pod),
			)

			updatedPod := &corev1.Pod{}
			podName := types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}

			if err := r.Get(ctx, podName, updatedPod); err != nil {
				return common.ReconcileError(err)
			}

			// For existing cluster operations, no grace period for immediate responsiveness
			if err := utils.CheckPodFailed(updatedPod); err != nil {
				// When IgnoreSidecarFailure is set and the Aerospike server
				// container is still running, the failure is sidecar-only — skip it.
				if ignoreSidecar && utils.IsAerospikeServerReady(updatedPod) {
					r.Log.Info("Pod has sidecar failure, ignoring per IgnoreSidecarFailure",
						"pod", utils.GetNamespacedName(updatedPod), "reason", err.Error())
				} else {
					return common.ReconcileError(err)
				}
			}

			// isPodUpgraded requires full pod readiness, which fails for sidecar-failed
			// pods. When IgnoreSidecarFailure is set and the server is running, fall back
			// to checking only whether the container images are on the desired versions.
			podUpgraded := r.isPodUpgraded(updatedPod) ||
				(ignoreSidecar && utils.IsAerospikeServerReady(updatedPod) && r.isPodOnDesiredImage(updatedPod, false))

			if !podUpgraded {
				break
			}

			updatedPods.Insert(pod.Name)

			r.Log.Info("Pod is upgraded/downgraded", "pod", utils.GetNamespacedName(updatedPod))
		}

		if len(updatedPods) == len(podsToCheck) {
			r.Log.Info("Pods are upgraded/downgraded", "pods", podNames)
			return common.ReconcileSuccess()
		}

		time.Sleep(retryInterval)
	}

	r.Log.Info(
		"Timed out waiting for Pods to come up with new image", "pods",
		podNames,
	)

	return common.ReconcileRequeueAfter(asdbv1.RequeueIntervalSeconds10)
}

// cleanupPods checks pods and status before scale-up to detect and fix any
// status anomalies.
func (r *SingleClusterReconciler) cleanupPods(
	ctx context.Context, podNames []string, rackState *RackState,
) error {
	if len(podNames) == 0 {
		return nil
	}

	r.Log.Info("Removing PVC for removed Pods", "pods", podNames)

	// Delete PVCs if cascadeDelete
	pvcItems, err := r.getPodsPVCList(ctx, podNames, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return fmt.Errorf(
			"find PVCs for Pods %s: %w",
			strings.Join(utils.NamespacedNames(r.aeroCluster.Namespace, podNames), ", "), err,
		)
	}

	storage := rackState.Rack.Storage
	if err = r.removePVCs(ctx, &storage, pvcItems); err != nil {
		return fmt.Errorf(
			"clean up PVCs for Pods %s: %w",
			strings.Join(utils.NamespacedNames(r.aeroCluster.Namespace, podNames), ", "), err,
		)
	}

	return r.cleanupPodMeshAndStatus(ctx, podNames)
}

// cleanupPodMeshAndStatus clears mesh references (tip-hostnames, alumni) on
// peer pods, removes per-pod services (MultiPodPerHost), and purges pod status
// entries. It does not touch PVCs — callers that need PVC cleanup should handle
// that separately.
func (r *SingleClusterReconciler) cleanupPodMeshAndStatus(ctx context.Context, podNames []string) error {
	var needStatusCleanup []string

	clusterPodList, err := r.getClusterPodList(ctx)
	if err != nil {
		return fmt.Errorf("clean up Pod PVCs: %w", err)
	}

	podNameSet := sets.NewString(podNames...)

	for _, podName := range podNames {
		// Clear references to this pod in the running cluster.
		for idx := range clusterPodList.Items {
			np := &clusterPodList.Items[idx]
			if !utils.IsPodRunningAndReady(np) {
				r.Log.Info(
					"Pod is not running and ready. Skip clearing from tipHostnames.",
					"pod", utils.GetNamespacedName(np), "hostsToRemove", podNames,
				)

				continue
			}

			if podNameSet.Has(np.Name) {
				// Skip running info commands on pods which are being cleaned
				// up.
				continue
			}

			// TODO: We remove node from the end. Nodes will not have seed of successive nodes
			// So this will be no op.
			// We should tip in all nodes the same seed list,
			// then only this will have any impact. Is it really necessary?

			// TODO: tip after scale-up and create
			// All nodes from other rack
			r.Log.Info(
				"About to remove host from tipHostnames and reset alumni in Pod...",
				"podToRemove", podName, "pod", utils.GetNamespacedName(np),
			)

			if err := r.tipClearHostname(ctx, np, podName); err != nil {
				r.Log.V(2).Info("Failed to tipClear", "hostName", podName, "pod", utils.GetNamespacedName(np))
			}

			if err := r.alumniReset(ctx, np); err != nil {
				r.Log.V(2).Info("Failed to reset alumni for Pod", "pod", utils.GetNamespacedName(np))
			}
		}

		// Try to delete the corresponding pod service if it was created.
		// networkLoadBalancer creates one even when multiPodPerHost is false.
		// Status covers a pod removed in the same update that leaves networkLoadBalancer.
		if isPodServiceManaged(
			asdbv1.GetBool(r.aeroCluster.Spec.PodSpec.MultiPodPerHost),
			r.aeroCluster.Spec.AerospikeNetworkPolicy.UsesNetworkLoadBalancer(),
			r.aeroCluster.Status.AerospikeNetworkPolicy.UsesNetworkLoadBalancer(),
		) {
			// Remove service for pod
			// TODO: make it more robust, what if it fails
			if err := r.deletePodService(
				ctx, podName, r.aeroCluster.Namespace,
			); err != nil {
				return err
			}
		}

		if _, ok := r.aeroCluster.Status.Pods[podName]; ok {
			needStatusCleanup = append(needStatusCleanup, podName)
		}
	}

	if len(needStatusCleanup) > 0 {
		r.Log.Info("Removing Pod status for dangling Pods", "pods", podNames)

		if err := r.removePodStatus(ctx, needStatusCleanup); err != nil {
			return fmt.Errorf(
				"clean up Pod status for Pods %s: %w",
				strings.Join(utils.NamespacedNames(r.aeroCluster.Namespace, needStatusCleanup), ", "), err,
			)
		}
	}

	return nil
}

// removePodStatus removes podNames from the cluster's pod status.
// Assumes the pods are not running so that the no concurrent update to this pod status is possible.
func (r *SingleClusterReconciler) removePodStatus(ctx context.Context, podNames []string) error {
	if len(podNames) == 0 {
		return nil
	}

	patches := make([]jsonpatch.PatchOperation, 0, len(podNames))

	for _, podName := range podNames {
		patch := jsonpatch.PatchOperation{
			Operation: "remove",
			Path:      "/status/pods/" + podName,
		}
		patches = append(patches, patch)
	}

	return r.patchPodStatus(ctx, patches)
}

func (r *SingleClusterReconciler) cleanupDanglingPodsRack(
	ctx context.Context, sts *appsv1.StatefulSet, rackState *RackState) error {
	// Clean up any dangling resources associated with the new pods.
	// This implements a safety net to protect scale up against failed cleanup operations when cluster
	// is scaled down.
	var danglingPods []string

	// Find dangling pods in the status of the cluster.
	for podName := range r.aeroCluster.Status.Pods {
		rackID, rackRevision, err := utils.GetRackIDAndRevisionFromPodName(r.aeroCluster.Name, podName)
		if err != nil {
			return fmt.Errorf(
				"get rack ID for Pod %s: %w", utils.NamespacedName(r.aeroCluster.Namespace, podName), err,
			)
		}

		if rackID != rackState.Rack.ID || rackRevision != rackState.Rack.Revision {
			// This pod is from other rack, so skip it
			continue
		}

		ordinal, err := getSTSPodOrdinal(podName)
		if err != nil {
			return fmt.Errorf(
				"invalid Pod name %s: %w", utils.NamespacedName(r.aeroCluster.Namespace, podName), err,
			)
		}

		if *ordinal >= *sts.Spec.Replicas {
			danglingPods = append(danglingPods, podName)
		}
	}

	if len(danglingPods) > 0 {
		if err := r.cleanupPods(ctx, danglingPods, rackState); err != nil {
			return fmt.Errorf(
				"clean up dangling Pods %s in rack %d: %w",
				strings.Join(utils.NamespacedNames(r.aeroCluster.Namespace, danglingPods), ", "),
				rackState.Rack.ID, err,
			)
		}
	}

	return nil
}

// getIgnorablePods returns the set of pod names whose Aerospike server container
// is not running and that can be safely skipped during cluster stability checks:
//  1. Not-ready pods from racksToDelete or force-blocked-from-roster racks whose
//     server container is not running.
//  2. Server-failed pods including old revisions pods from configured racks within the MaxIgnorablePods budget.
//
// Only pods whose Aerospike server container is not running are considered
// ignorable. Pods with a running server but a failing sidecar are never added
// here; they remain full participants in cluster operations (host connections,
// roster, etc.) and are handled separately via getSidecarNotReadyPods.
func (r *SingleClusterReconciler) getIgnorablePods(
	ctx context.Context, racksToDelete []asdbv1.Rack, configuredRacks []RackState,
) (sets.Set[string], error) {
	ignorablePodNames := sets.Set[string]{}
	ignorableRackIDs := sets.Set[int]{}

	ignorableRacks := append([]asdbv1.Rack{}, racksToDelete...)
	ignorableRacks = append(ignorableRacks, getRacksToBeBlockedFromRoster(r.Log, configuredRacks)...)

	for rackIdx := range ignorableRacks {
		rackPods, err := r.getRackPodList(ctx, ignorableRacks[rackIdx].ID, ignorableRacks[rackIdx].Revision)
		if err != nil {
			return nil, err
		}

		for podIdx := range rackPods.Items {
			pod := &rackPods.Items[podIdx]
			// Only ignore pods whose server container is not running.
			// Pods with a running server but a failing sidecar are still reachable
			// and must participate in cluster operations.
			if !utils.IsAerospikeServerReady(pod) {
				ignorablePodNames.Insert(pod.Name)
			}
		}

		ignorableRackIDs.Insert(ignorableRacks[rackIdx].ID)
	}

	for idx := range configuredRacks {
		rackState := &configuredRacks[idx]
		if ignorableRackIDs.Has(rackState.Rack.ID) {
			// Already handled above
			continue
		}

		failedAllowed, _ := intstr.GetScaledValueFromIntOrPercent(
			r.aeroCluster.Spec.RackConfig.MaxIgnorablePods, int(rackState.Size), false,
		)

		if failedAllowed == 0 {
			continue
		}

		podList, err := r.getAllRevisionRackPodList(ctx, rackState.Rack.ID)
		if err != nil {
			return nil, err
		}

		var oldRevisionFailed, currentRevisionFailed, pendingPod []string

		currentRevision := rackState.Rack.Revision

		for podIdx := range podList.Items {
			pod := &podList.Items[podIdx]

			if !utils.IsPodRunningAndReady(pod) {
				if isPodUnschedulable, _ := utils.IsPodReasonUnschedulable(pod); isPodUnschedulable {
					pendingPod = append(pendingPod, pod.Name)
					continue
				}

				if !utils.IsAerospikeServerReady(pod) {
					// Old-revision pods belong to an STS that is being replaced and cannot
					// recover on their own. Prioritise them so they always consume the
					// maxIgnorablePods budget first, leaving leftover capacity for
					// current-revision pods which may still recover.
					if pod.Labels[asdbv1.AerospikeRackRevisionLabel] != currentRevision {
						oldRevisionFailed = append(oldRevisionFailed, pod.Name)
					} else {
						currentRevisionFailed = append(currentRevisionFailed, pod.Name)
					}
				}
			}
		}

		// Budget priority order:
		// 1. Pending (unschedulable) — least likely to recover on their own
		// 2. Old-revision failed — STS is being replaced, recovery is impossible
		// 3. Current-revision failed — may recover; use remaining budget only

		failedPod := make([]string, 0, len(pendingPod)+len(oldRevisionFailed)+len(currentRevisionFailed))
		failedPod = append(failedPod, pendingPod...)
		failedPod = append(failedPod, oldRevisionFailed...)
		failedPod = append(failedPod, currentRevisionFailed...)

		for podIdx := range failedPod {
			if failedAllowed <= 0 {
				break
			}

			ignorablePodNames.Insert(failedPod[podIdx])

			failedAllowed--
		}
	}

	return ignorablePodNames, nil
}

func (r *SingleClusterReconciler) getPodsPVCList(
	ctx context.Context, podNames []string, rackID int, rackRevision string,
) ([]corev1.PersistentVolumeClaim, error) {
	pvcListItems, err := r.getRackPVCList(ctx, rackID, rackRevision)
	if err != nil {
		return nil, err
	}

	// https://github.com/kubernetes/kubernetes/issues/72196
	// No regex support in field-selector
	// Can not get pvc having matching podName. Need to check more.
	var podPVCs []corev1.PersistentVolumeClaim

	for idx := range pvcListItems {
		pvc := pvcListItems[idx]
		for _, podName := range podNames {
			// Get PVC belonging to pod only
			if strings.HasSuffix(pvc.Name, podName) {
				podPVCs = append(podPVCs, pvc)
			}
		}
	}

	return podPVCs, nil
}

func (r *SingleClusterReconciler) getClusterPodList(ctx context.Context) (
	*corev1.PodList, error,
) {
	// List the pods for this aeroCluster's statefulset
	podList := &corev1.PodList{}
	labelSelector := labels.SelectorFromSet(utils.LabelsForAerospikeCluster(r.aeroCluster.Name))
	listOps := &client.ListOptions{
		Namespace: r.aeroCluster.Namespace, LabelSelector: labelSelector,
	}

	// TODO: Should we add check to get only non-terminating pod? What if it is rolling restart
	if err := r.List(ctx, podList, listOps); err != nil {
		return nil, err
	}

	return podList, nil
}

func getFQDNForPod(aeroCluster *asdbv1.AerospikeCluster, host string) string {
	return fmt.Sprintf("%s.%s.%s", host, aeroCluster.Name, aeroCluster.Namespace)
}

// GetEndpointsFromInfo returns the aerospike endpoints as a slice of host:port based on context and addressName passed
// from the info endpointsMap. It returns an empty slice if the access address with addressName is not found in
// endpointsMap.
// E.g. addressName are access, alternate-access
func GetEndpointsFromInfo(
	aeroCtx, addressName string, endpointsMap map[string]string,
) []string {
	addressKeyPrefix := aeroCtx + "."

	if addressName != "" {
		addressKeyPrefix += addressName + "-"
	}

	portStr, ok := endpointsMap[addressKeyPrefix+"port"]
	if !ok {
		return nil
	}

	port, err := strconv.ParseInt(portStr, 10, 32)
	if err != nil || port == 0 {
		return nil
	}

	hostsStr, ok := endpointsMap[addressKeyPrefix+"addresses"]
	if !ok {
		return nil
	}

	hosts := strings.Split(hostsStr, ",")
	endpoints := make([]string, 0, len(hosts))

	for _, host := range hosts {
		endpoints = append(
			endpoints, net.JoinHostPort(host, strconv.Itoa(int(port))),
		)
	}

	return endpoints
}

func getPodNames(pods []*corev1.Pod) []string {
	podNames := make([]string, 0, len(pods))

	for _, pod := range pods {
		podNames = append(podNames, pod.Name)
	}

	return podNames
}

//nolint:gocyclo // for readability
func (r *SingleClusterReconciler) handleNSOrDeviceRemoval(
	ctx context.Context, rackState *RackState, podsToRestart []*corev1.Pod) error {
	var (
		rackStatus     asdbv1.Rack
		removedDevices []string
		removedFiles   []string
	)

	rackFound := false

	for idx := range r.aeroCluster.Status.RackConfig.Racks {
		rackStatus = r.aeroCluster.Status.RackConfig.Racks[idx]
		if rackStatus.ID == rackState.Rack.ID && rackStatus.Revision == rackState.Rack.Revision {
			rackFound = true
			break
		}
	}

	if !rackFound {
		r.Log.Info("Could not find rack status, skipping namespace device handling", "ID", rackState.Rack.ID)
		return nil
	}

	// In case of checkpoint path change, the old path is useless and intermediate ops can leave stale files behind
	// in the old path. Clean the path explicitly.
	statusCkptPath := asdbv1.GetIndexCheckpointPath(rackStatus.AerospikeConfig.Value)
	specCkptPath := asdbv1.GetIndexCheckpointPath(rackState.Rack.AerospikeConfig.Value)

	if statusCkptPath != "" && statusCkptPath != specCkptPath {
		removedFiles = append(removedFiles, statusCkptPath+"/*")
	}

	for _, statusNamespace := range rackStatus.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{}) {
		namespaceFound := false

		for _, specNamespace := range rackState.Rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{}) {
			if specNamespace.(map[string]interface{})[asdbv1.ConfKeyName] !=
				statusNamespace.(map[string]interface{})[asdbv1.ConfKeyName] {
				continue
			}

			namespaceFound = true
			specStorage := specNamespace.(map[string]interface{})[asdbv1.ConfKeyStorageEngine].(map[string]interface{})
			statusStorage := statusNamespace.(map[string]interface{})[asdbv1.ConfKeyStorageEngine].(map[string]interface{})

			statusDevices := sets.Set[string]{}
			specDevices := sets.Set[string]{}

			if statusStorage["devices"] != nil {
				for _, statusDeviceInterface := range statusStorage["devices"].([]interface{}) {
					statusDevices.Insert(strings.Fields(statusDeviceInterface.(string))...)
				}
			}

			if specStorage["devices"] != nil {
				for _, specDeviceInterface := range specStorage["devices"].([]interface{}) {
					specDevices.Insert(strings.Fields(specDeviceInterface.(string))...)
				}
			}

			removedDevicesPerNS := sets.List(statusDevices.Difference(specDevices))
			for _, removedDevice := range removedDevicesPerNS {
				deviceName := getVolumeNameFromDevicePath(rackStatus.Storage.Volumes, removedDevice)
				r.Log.Info(
					"Device is removed from namespace", "device", deviceName, "namespace",
					specNamespace.(map[string]interface{})[asdbv1.ConfKeyName],
				)

				removedDevices = append(removedDevices, deviceName)
			}

			statusFiles := sets.Set[string]{}
			specFiles := sets.Set[string]{}

			if statusStorage["files"] != nil {
				for _, statusFileInterface := range statusStorage["files"].([]interface{}) {
					statusFiles.Insert(strings.Fields(statusFileInterface.(string))...)
				}
			}

			if specStorage["files"] != nil {
				for _, specFileInterface := range specStorage["files"].([]interface{}) {
					specFiles.Insert(strings.Fields(specFileInterface.(string))...)
				}
			}

			removedFilesPerNS := sets.List(statusFiles.Difference(specFiles))
			if len(removedFilesPerNS) > 0 {
				removedFiles = append(removedFiles, removedFilesPerNS...)
			}

			var statusMounts []string

			specMounts := sets.Set[string]{}

			if statusNamespace.(map[string]interface{})[asdbv1.ConfKeyIndexType] != nil {
				statusIndex := statusNamespace.(map[string]interface{})[asdbv1.ConfKeyIndexType].(map[string]interface{})
				if statusIndex[asdbv1.ConfKeyMounts] != nil {
					for _, statusMountInterface := range statusIndex[asdbv1.ConfKeyMounts].([]interface{}) {
						statusMounts = append(statusMounts, strings.Fields(statusMountInterface.(string))...)
					}
				}
			}

			if specNamespace.(map[string]interface{})[asdbv1.ConfKeyIndexType] != nil {
				specIndex := specNamespace.(map[string]interface{})[asdbv1.ConfKeyIndexType].(map[string]interface{})
				if specIndex[asdbv1.ConfKeyMounts] != nil {
					for _, specMountInterface := range specIndex[asdbv1.ConfKeyMounts].([]interface{}) {
						specMounts.Insert(strings.Fields(specMountInterface.(string))...)
					}
				}
			}

			indexMountRemoved := false

			for index, statusMount := range statusMounts {
				statusMounts[index] += "/*"

				if !specMounts.Has(statusMount) {
					indexMountRemoved = true
				}
			}

			if indexMountRemoved {
				removedFiles = append(removedFiles, statusMounts...)
			}

			break
		}

		if !namespaceFound {
			r.Log.Info(
				"Namespace is deleted", "namespace", statusNamespace.(map[string]interface{})[asdbv1.ConfKeyName],
			)

			statusStorage := statusNamespace.(map[string]interface{})[asdbv1.ConfKeyStorageEngine].(map[string]interface{})

			if statusStorage["devices"] != nil {
				var statusDevices []string
				for _, statusDeviceInterface := range statusStorage["devices"].([]interface{}) {
					statusDevices = append(statusDevices, strings.Fields(statusDeviceInterface.(string))...)
				}

				for _, statusDevice := range statusDevices {
					deviceName := getVolumeNameFromDevicePath(rackStatus.Storage.Volumes, statusDevice)
					removedDevices = append(removedDevices, deviceName)
				}
			}

			if statusStorage["files"] != nil {
				var statusFiles []string
				for _, statusFileInterface := range statusStorage["files"].([]interface{}) {
					statusFiles = append(statusFiles, strings.Fields(statusFileInterface.(string))...)
				}

				removedFiles = append(removedFiles, statusFiles...)
			}

			if statusNamespace.(map[string]interface{})[asdbv1.ConfKeyIndexType] != nil {
				statusIndex := statusNamespace.(map[string]interface{})[asdbv1.ConfKeyIndexType].(map[string]interface{})
				if statusIndex[asdbv1.ConfKeyMounts] != nil {
					var statusMounts []string
					for _, statusMountInterface := range statusStorage[asdbv1.ConfKeyMounts].([]interface{}) {
						statusMounts = append(statusMounts, strings.Fields(statusMountInterface.(string))...)
					}

					for index := range statusMounts {
						removedFiles = append(removedFiles, statusMounts[index]+"/*")
					}
				}
			}
		}
	}

	for _, pod := range podsToRestart {
		err := r.handleNSOrDeviceRemovalPerPod(ctx, removedDevices, removedFiles, pod.Name)
		if err != nil {
			return err
		}
	}

	return nil
}

func (r *SingleClusterReconciler) handleNSOrDeviceRemovalPerPod(
	ctx context.Context, removedDevices, removedFiles []string, podName string,
) error {
	podStatus := r.aeroCluster.Status.Pods[podName]

	for _, file := range removedFiles {
		err := r.deleteFileStorage(podName, file)
		if err != nil {
			return err
		}
	}

	if len(removedDevices) > 0 {
		dirtyVolumes := sets.Set[string]{}
		dirtyVolumes.Insert(removedDevices...)
		dirtyVolumes.Insert(podStatus.DirtyVolumes...)

		patches := make([]jsonpatch.PatchOperation, 0, 1)

		patch1 := jsonpatch.PatchOperation{
			Operation: patchOperationReplace,
			Path:      "/status/pods/" + podName + "/dirtyVolumes",
			Value:     sets.List(dirtyVolumes),
		}
		patches = append(patches, patch1)

		if err := r.patchPodStatus(ctx, patches); err != nil {
			return err
		}
	}

	return nil
}

func (r *SingleClusterReconciler) getNSAddedDevices(ctx context.Context, rackState *RackState) ([]string, error) {
	var (
		rackStatus asdbv1.Rack
		volumes    []string
	)

	newAeroCluster := &asdbv1.AerospikeCluster{}
	if err := r.Get(
		ctx, types.NamespacedName{
			Name: r.aeroCluster.Name, Namespace: r.aeroCluster.Namespace,
		}, newAeroCluster,
	); err != nil {
		return nil, err
	}

	rackFound := false

	for idx := range newAeroCluster.Status.RackConfig.Racks {
		rackStatus = newAeroCluster.Status.RackConfig.Racks[idx]
		if rackStatus.ID == rackState.Rack.ID && rackStatus.Revision == rackState.Rack.Revision {
			rackFound = true
			break
		}
	}

	if !rackFound {
		r.Log.Info("Could not find rack status, skipping namespace device handling", "ID", rackState.Rack.ID)
		return nil, nil
	}

	for _, specNamespace := range rackState.Rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{}) {
		namespaceFound := false

		for _, statusNamespace := range rackStatus.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{}) {
			if specNamespace.(map[string]interface{})[asdbv1.ConfKeyName] !=
				statusNamespace.(map[string]interface{})[asdbv1.ConfKeyName] {
				continue
			}

			namespaceFound = true
			specStorage := specNamespace.(map[string]interface{})[asdbv1.ConfKeyStorageEngine].(map[string]interface{})
			statusStorage := statusNamespace.(map[string]interface{})[asdbv1.ConfKeyStorageEngine].(map[string]interface{})

			var specDevices []string

			statusDevices := sets.Set[string]{}

			if specStorage["devices"] != nil {
				for _, specDeviceInterface := range specStorage["devices"].([]interface{}) {
					specDevices = append(specDevices, strings.Fields(specDeviceInterface.(string))...)
				}
			}

			if statusStorage["devices"] != nil {
				for _, statusDeviceInterface := range statusStorage["devices"].([]interface{}) {
					statusDevices.Insert(strings.Fields(statusDeviceInterface.(string))...)
				}
			}

			for _, specDevice := range specDevices {
				if !statusDevices.Has(specDevice) {
					r.Log.Info(
						"Device is added in namespace",
					)

					deviceName := getVolumeNameFromDevicePath(rackState.Rack.Storage.Volumes, specDevice)
					volumes = append(volumes, deviceName)
				}
			}

			break
		}

		if !namespaceFound {
			r.Log.Info(
				"Namespace added",
			)

			specStorage := specNamespace.(map[string]interface{})[asdbv1.ConfKeyStorageEngine].(map[string]interface{})
			if specStorage["type"] == "device" && specStorage["devices"] != nil {
				var specDevices []string
				for _, specDeviceInterface := range specStorage["devices"].([]interface{}) {
					specDevices = append(specDevices, strings.Fields(specDeviceInterface.(string))...)
				}

				for _, specDevice := range specDevices {
					deviceName := getVolumeNameFromDevicePath(rackState.Rack.Storage.Volumes, specDevice)
					volumes = append(volumes, deviceName)
				}
			}
		}
	}

	return volumes, nil
}

func (r *SingleClusterReconciler) handleNSOrDeviceAddition(volumes []string, podName string) RestartType {
	podStatus := r.aeroCluster.Status.Pods[podName]

	for _, volume := range volumes {
		r.Log.Info(
			"Checking dirty volumes list", "device", volume, "podname", podName,
		)

		if utils.ContainsString(podStatus.DirtyVolumes, volume) {
			return podRestart
		}
	}

	return quickRestart
}

func getVolumeNameFromDevicePath(volumes []asdbv1.VolumeSpec, s string) string {
	for idx := range volumes {
		if volumes[idx].Aerospike != nil && volumes[idx].Aerospike.Path == s {
			return volumes[idx].Name
		}
	}

	return ""
}

func (r *SingleClusterReconciler) deleteFileStorage(podName, fileName string) error {
	cmd := []string{
		"bash", "-c", fmt.Sprintf(
			"rm -rf %s",
			fileName,
		),
	}
	r.Log.Info(
		"Deleting file", "file", fileName, "cmd", cmd, "podname", podName,
	)

	podNamespacedName := types.NamespacedName{Name: podName, Namespace: r.aeroCluster.Namespace}

	stdout, stderr, err := utils.Exec(podNamespacedName, asdbv1.AerospikeServerContainerName,
		cmd, r.KubeClient, r.KubeConfig)
	if err != nil {
		r.Log.V(1).Info(
			"File deletion failed", "pod", utils.NewNamespacedName(r.aeroCluster.Namespace, podName),
			"stdout", stdout, "stderr", stderr,
		)

		return fmt.Errorf("delete file: %w", err)
	}

	return nil
}

func (r *SingleClusterReconciler) getConfigMap(ctx context.Context, rackIdentifier string) (*corev1.ConfigMap, error) {
	cmName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster, rackIdentifier)
	confMap := &corev1.ConfigMap{}

	if err := r.Get(ctx, cmName, confMap); err != nil {
		return nil, err
	}

	return confMap, nil
}

// configDiff compares the rack's aerospikeConfig in the spec with the config last applied
// to the pod. It returns the parameters that differ and the version of the config schema
// used to compare them. The schema is the one the webhook validated against, and two
// cases are logged:
//   - On a fallback, which the cluster's validation policy has to allow, defaults and
//     dynamic flags come from a lower version's schema.
//   - A pod whose server version runs without a schema, which the operator has to allow,
//     gets no diff and no schema version, so any config change on it is applied by a
//     restart.
//
// When the version has no schema and neither applies, the version is used unchanged and
// the diff falls back to a rolling restart as before.
func (r *SingleClusterReconciler) configDiff(rackState *RackState, pod *corev1.Pod) (
	specToStatusDiffs asconfig.DynamicConfigMap, schemaVersion string, err error,
) {
	serverContainer := getContainer(pod.Spec.Containers, asdbv1.AerospikeServerContainerName)

	version, err := asdbv1.GetImageVersion(serverContainer.Image)
	if err != nil {
		return nil, "", err
	}

	schema := configschema.Resolve(version, r.aeroCluster.Spec.ValidationPolicy)

	switch {
	case schema.Skip:
		r.Log.Info("Server version has no config schema, applying config changes by a restart",
			"pod", utils.GetNamespacedName(pod), "version", version)

		return nil, "", nil
	case schema.FellBack:
		r.Log.Info("Server version has no config schema, computing config changes with a lower schema",
			"pod", utils.GetNamespacedName(pod), "version", version, "schemaVersion", schema.SchemaVersion)
	}

	specToStatusDiffs, err = getConfDiff(
		r.Log, rackState.Rack.AerospikeConfig.Value, pod.Annotations, schema.SchemaVersion)
	if err != nil {
		return nil, "", err
	}

	return specToStatusDiffs, schema.SchemaVersion, nil
}

// isAllDynamicConfig checks if all the configuration changes can be applied dynamically
func isAllDynamicConfig(log logger, specToStatusDiffs asconfig.DynamicConfigMap, version string) bool {
	isDynamic, err := asconfig.IsAllDynamicConfig(log, specToStatusDiffs, version)
	if err != nil {
		log.Info("Failed to check if all config is dynamic, fallback to rolling restart", "error", err.Error())
		return false
	}

	if !isDynamic {
		log.Info("Config contains static field changes; dynamic update not possible.", "specToStatusDiffs", specToStatusDiffs)
		return false
	}

	return true
}

func getFlatConfig(log logger, confStr string) (*asconfig.Conf, error) {
	asConf, err := asconfig.NewASConfigFromBytes(log, []byte(confStr), asconfig.AeroConfig)
	if err != nil {
		return nil, fmt.Errorf("load ConfigMap via management lib: %w", err)
	}

	return asConf.GetFlatMap(), nil
}

// runningAerospikeConfig returns the aerospikeConfig the pod's server is actually running.
// Returns nil when the pod carries no rendered config.
func runningAerospikeConfig(log logger, pod *corev1.Pod) (map[string]interface{}, error) {
	confStr := pod.Annotations[asdbv1.AerospikeConfAnnotation]
	if confStr == "" {
		return nil, nil
	}

	asConf, err := asconfig.NewASConfigFromBytes(log, []byte(confStr), asconfig.AeroConfig)
	if err != nil {
		return nil, fmt.Errorf("parse %s annotation of Pod %s: %w",
			asdbv1.AerospikeConfAnnotation, utils.GetNamespacedNameString(pod), err)
	}

	// ToMap renders list sections as []asconfig.Conf and sizes as uint64; the api/v1
	// accessors want the CR's []interface{} and a type GetIntType accepts.
	raw, err := json.Marshal(asConf.ToMap())
	if err != nil {
		return nil, err
	}

	conf := map[string]interface{}{}
	if err := json.Unmarshal(raw, &conf); err != nil {
		return nil, fmt.Errorf("parse %s annotation of Pod %s: %w",
			asdbv1.AerospikeConfAnnotation, utils.GetNamespacedNameString(pod), err)
	}

	return conf, nil
}

// getConfDiff retrieves the configuration differences between the spec and status Aerospike configurations.
func getConfDiff(log logger, specConfig map[string]interface{}, podAnnotations map[string]string,
	version string) (asconfig.DynamicConfigMap, error) {
	statusFromAnnotation, ok := podAnnotations[asdbv1.AerospikeConfAnnotation]
	if !ok {
		log.Info("Pod annotation 'aerospikeConf' missing")
		return nil, nil
	}

	asConfStatus, err := getFlatConfig(log, statusFromAnnotation)
	if err != nil {
		return nil, fmt.Errorf("load ConfigMap via management lib: %w", err)
	}

	asConf, err := asconfig.NewMapAsConfig(log, specConfig)
	if err != nil {
		return nil, fmt.Errorf("load ConfigMap via management lib: %w", err)
	}

	// special handling for DNE in ldap configurations
	specConfFile := asConf.ToConfFile()
	specConfFile = strings.ReplaceAll(specConfFile, "$${_DNE}{un}", "${un}")
	specConfFile = strings.ReplaceAll(specConfFile, "$${_DNE}{dn}", "${dn}")

	asConfSpec, err := getFlatConfig(log, specConfFile)
	if err != nil {
		return nil, fmt.Errorf("load ConfigMap via management lib: %w", err)
	}

	specToStatusDiffs, err := asconfig.ConfDiff(log, *asConfSpec, *asConfStatus,
		true, version)
	if err != nil {
		log.Info("Failed to get config diff to change config dynamically, fallback to rolling restart",
			"error", err.Error())

		return nil, nil
	}

	return specToStatusDiffs, nil
}

func (r *SingleClusterReconciler) patchPodStatus(ctx context.Context, patches []jsonpatch.PatchOperation) error {
	if len(patches) == 0 {
		return nil
	}

	jsonPatchJSON, err := json.Marshal(patches)
	if err != nil {
		return err
	}

	constantPatch := client.RawPatch(types.JSONPatchType, jsonPatchJSON)

	patchedAerospikeCluster := &asdbv1.AerospikeCluster{ObjectMeta: metav1.ObjectMeta{
		Name:      r.aeroCluster.Name,
		Namespace: r.aeroCluster.Namespace,
	}}

	if err := retry.OnError(retry.DefaultBackoff, func(_ error) bool {
		// Customize the error check for retrying, return true to retry, false to stop retrying
		return true
	}, func() error {
		// Patch the resource
		// Since the pod status is updated from pod init container,
		// set the field owner to "pod" for pod status updates.
		if err := r.Client.Status().Patch(
			ctx, patchedAerospikeCluster, constantPatch, client.FieldOwner("pod"),
		); err != nil {
			return fmt.Errorf("update status: %w", err)
		}

		r.Log.Info("Pod status patched successfully")

		return nil
	}); err != nil {
		return err
	}

	r.aeroCluster.Status.Pods = patchedAerospikeCluster.Status.Pods

	return nil
}

func (r *SingleClusterReconciler) onDemandOperationType(podName string, onDemandQuickRestarts,
	onDemandPodRestarts sets.Set[string]) RestartType {
	switch {
	case onDemandQuickRestarts.Has(podName):
		return quickRestart
	case onDemandPodRestarts.Has(podName):
		return podRestart
	}

	return noRestart
}

func (r *SingleClusterReconciler) updateOperationStatus(
	ctx context.Context, restartedASDPodNames, restartedPodNames []string) error {
	if len(restartedASDPodNames)+len(restartedPodNames) == 0 || len(r.aeroCluster.Spec.Operations) == 0 {
		return nil
	}

	statusOps := lib.DeepCopy(r.aeroCluster.Status.Operations).([]asdbv1.OperationSpec)

	allPodNames := asdbv1.GetAllPodNames(r.aeroCluster.Status.Pods)

	quickRestartsSet := sets.New(restartedASDPodNames...)
	podRestartsSet := sets.New(restartedPodNames...)

	specOp := r.aeroCluster.Spec.Operations[0]

	var specPods sets.Set[string]

	// If no pod list is provided, it indicates that all pods need to be restarted.
	if len(specOp.PodList) == 0 {
		specPods = allPodNames
	} else {
		specPods = sets.New(specOp.PodList...)
	}

	opFound := false

	for idx := range statusOps {
		statusOp := &statusOps[idx]
		if statusOp.ID == specOp.ID {
			opFound = true

			if len(statusOp.PodList) != 0 {
				statusPods := sets.New(statusOp.PodList...)

				if statusOp.Kind == asdbv1.OperationWarmRestart {
					if quickRestartsSet.Len() > 0 {
						statusOp.PodList = statusPods.Union(quickRestartsSet.Intersection(specPods)).UnsortedList()
					}

					// If the operation is a warm restart and the pod undergoes a cold restart for any reason,
					// we will still consider the warm restart operation as completed for that pod.
					if podRestartsSet.Len() > 0 {
						statusOp.PodList = statusPods.Union(podRestartsSet.Intersection(specPods)).UnsortedList()
					}
				}

				if statusOp.Kind == asdbv1.OperationPodRestart && podRestartsSet != nil {
					statusOp.PodList = statusPods.Union(podRestartsSet.Intersection(specPods)).UnsortedList()
				}
			}

			break
		}
	}

	if !opFound {
		var podList []string

		if specOp.Kind == asdbv1.OperationWarmRestart {
			if quickRestartsSet.Len() > 0 {
				podList = quickRestartsSet.Intersection(specPods).UnsortedList()
			}

			// If the operation is a warm restart and the pod undergoes a cold restart for any reason,
			// we will still consider the warm restart operation as completed for that pod.
			if podRestartsSet.Len() > 0 {
				podList = append(podList, podRestartsSet.Intersection(specPods).UnsortedList()...)
			}
		}

		if specOp.Kind == asdbv1.OperationPodRestart && podRestartsSet != nil {
			podList = podRestartsSet.Intersection(specPods).UnsortedList()
		}

		statusOps = append(statusOps, asdbv1.OperationSpec{
			ID:      specOp.ID,
			Kind:    specOp.Kind,
			PodList: podList,
		})
	}

	// Get the old object, it may have been updated in between.
	newAeroCluster := &asdbv1.AerospikeCluster{}
	if err := r.Get(
		ctx, types.NamespacedName{
			Name: r.aeroCluster.Name, Namespace: r.aeroCluster.Namespace,
		}, newAeroCluster,
	); err != nil {
		return err
	}

	newAeroCluster.Status.Operations = statusOps

	if err := r.patchStatus(ctx, newAeroCluster); err != nil {
		return fmt.Errorf("update status: %w", err)
	}

	return nil
}

// podsToRestart returns the pods that need to be restarted(quick/pod restart) based on the on-demand operations.
func (r *SingleClusterReconciler) podsToRestart(
	ctx context.Context) (quickRestarts, podRestarts sets.Set[string], err error) {
	quickRestarts = make(sets.Set[string])
	podRestarts = make(sets.Set[string])

	specOps := r.aeroCluster.Spec.Operations
	statusOps := r.aeroCluster.Status.Operations
	allPodNames := asdbv1.GetAllPodNames(r.aeroCluster.Status.Pods)

	// Check for pods with eviction-blocked annotation that need restart
	evictionBlockedPods, err := r.getEvictionBlockedPods(ctx)
	if err != nil {
		return quickRestarts, podRestarts, err
	}

	if evictionBlockedPods.Len() > 0 {
		// Add eviction-blocked pods to podRestarts (they need full pod restart)
		podRestarts.Insert(evictionBlockedPods.UnsortedList()...)
	}

	// If no spec operations, only return eviction-blocked pods
	// If the Spec.Operations and Status.Operations are equal, only return eviction-blocked pods
	if len(specOps) == 0 || reflect.DeepEqual(specOps, statusOps) {
		return quickRestarts, podRestarts, err
	}

	// Assuming only one operation is present in the spec.
	specOp := specOps[0]

	var (
		podsToRestart, specPods sets.Set[string]
	)
	// If no pod list is provided, it indicates that all pods need to be restarted.
	if len(specOp.PodList) == 0 {
		specPods = allPodNames
	} else {
		specPods = sets.New(specOp.PodList...)
	}

	opFound := false

	// If the operation is not present in the status, all pods need to be restarted.
	// If the operation is present in the status, only the pods that are not present in the status need to be restarted.
	// If the operation is present in the status and podList is empty, no pods need to be restarted.
	for _, statusOp := range statusOps {
		if statusOp.ID != specOp.ID {
			continue
		}

		var statusPods sets.Set[string]
		if len(statusOp.PodList) == 0 {
			statusPods = allPodNames
		} else {
			statusPods = sets.New(statusOp.PodList...)
		}

		podsToRestart = specPods.Difference(statusPods)
		opFound = true

		break
	}

	if !opFound {
		podsToRestart = specPods
	}

	// Separate pods to be restarted based on operation type
	if podsToRestart != nil && podsToRestart.Len() > 0 {
		switch specOp.Kind {
		case asdbv1.OperationWarmRestart:
			quickRestarts.Insert(podsToRestart.UnsortedList()...)
		case asdbv1.OperationPodRestart:
			podRestarts.Insert(podsToRestart.UnsortedList()...)
		}
	}

	return quickRestarts, podRestarts, err
}

// getEvictionBlockedPods returns pods that have eviction-blocked annotation and need restart
func (r *SingleClusterReconciler) getEvictionBlockedPods(ctx context.Context) (sets.Set[string], error) {
	evictionBlockedPods := make(sets.Set[string])

	// List all pods in the cluster namespace
	pods, err := r.getClusterPodList(ctx)
	if err != nil {
		return evictionBlockedPods, fmt.Errorf("list Pods: %w", err)
	}

	for idx := range pods.Items {
		// Check if pod has eviction-blocked annotation
		_, hasEvictionBlocked := pods.Items[idx].Annotations[asdbv1.EvictionBlockedAnnotation]
		if !hasEvictionBlocked {
			continue
		}

		// Add to eviction-blocked pods list
		evictionBlockedPods.Insert(pods.Items[idx].Name)
	}

	return evictionBlockedPods, nil
}

// mfdDelayForRestart returns the migrate-fill-delay value (delay) and a drainBeforeStability flag
// to pass to waitForMultipleNodesSafeStopReady.
//
// drainBeforeStability == true: MFD will be transiently raised above its steady-state value
// (override or DeleteLocalStorageOnRestart path), so the caller must zero MFD before the next
// stability check to let previously held fills drain, then raise to delay before quiesce.
//
// drainBeforeStability == false: no transient raise; MFD is set to delay (configMFD or 0)
// directly before the stability check. This corrects any stale elevated MFD left by a previous
// podRestart batch — including warm-only batches that follow a podRestart batch in a prior
// reconcile. MFD is not raised again before quiesce (it is already at delay).
//
// restartTypeMap == nil signals the upgrade path, where every pod is a full pod restart.
func (r *SingleClusterReconciler) mfdDelayForRestart(rackState *RackState, podsToRestart []*corev1.Pod,
	restartTypeMap map[string]RestartType) (delay uint32, drainBeforeStability bool, err error) {
	podRestartNeeded := restartTypeMap == nil // nil → upgrade path, always a full restart

	if !podRestartNeeded {
		for idx := range podsToRestart {
			if restartTypeMap[podsToRestart[idx].Name] == podRestart {
				podRestartNeeded = true
				break
			}
		}
	}

	// Condition 1: explicit override configured via RestartStrategy. Check before GetMigrateFillDelay
	// since override takes precedence and configMFD is not needed in this branch.
	// drainBeforeStability=true: MFD will be transiently raised to suppress fills during restart.
	if podRestartNeeded {
		if override := r.aeroCluster.Spec.RestartStrategy.GetOverrideMigrateFillDelay(); override > 0 {
			return override, true, nil
		}
	}

	configMFD, err := asdbv1.GetMigrateFillDelay(&rackState.Rack.AerospikeConfig)
	if err != nil {
		return 0, false, err
	}

	delay = uint32(configMFD) //nolint:gosec // migrate-fill-delay is bounded by uint32 range

	if !podRestartNeeded {
		// Warm-only batch: return configMFD so waitForMultipleNodesSafeStopReady can correct any
		// stale elevated MFD left by a previous podRestart batch (DynamicMigrateFillDelay guard
		// skips the call when MFD is already at configMFD).
		return delay, false, nil
	}

	// TODO: remove this block once DeleteLocalStorageOnRestart-based MFD toggling is deprecated.
	// drainBeforeStability=true: same transient-raise semantics as the override path.
	if asdbv1.GetBool(rackState.Rack.Storage.DeleteLocalStorageOnRestart) {
		localStorageClassSet := sets.New[string](rackState.Rack.Storage.LocalStorageClasses...)

		for idx := range rackState.Rack.Storage.Volumes {
			volume := &rackState.Rack.Storage.Volumes[idx]
			if volume.Source.PersistentVolume != nil &&
				localStorageClassSet.Has(volume.Source.PersistentVolume.StorageClass) {
				return delay, true, nil
			}
		}
	}

	// No explicit override and no local-storage condition: return configMFD with drain=false.
	// waitForMultipleNodesSafeStopReady will raise to configMFD before quiesce (restoring any
	// prior scale-down zero), skipping both the drain and the raise when already at configMFD.
	return delay, false, nil
}

// revertMFDToConfig sets migrate-fill-delay back to the aerospike.conf configured value.
// Racks[0] is used because webhook validation enforces migrate-fill-delay to be identical
// across all racks (aerospikecluster_validating_webhook.go).
// force bypasses the DynamicMigrateFillDelay guard — pass true at the end-of-reconcile
// safety net (reconciler.go) to protect against a stale shadow caused by a prior status
// patch failure; pass false for targeted reverts (e.g. crashed pods) where the guard is
// desirable to avoid unnecessary info calls.
func (r *SingleClusterReconciler) revertMFDToConfig(
	ctx context.Context,
	policy *as.ClientPolicy,
	ignorablePodNames sets.Set[string],
	force bool,
) common.ReconcileResult {
	configMFD, err := asdbv1.GetMigrateFillDelay(&r.aeroCluster.Spec.RackConfig.Racks[0].AerospikeConfig)
	if err != nil {
		return common.ReconcileError(fmt.Errorf("read configMFD for revert: %w", err))
	}

	return r.setMigrateFillDelay(ctx, policy,
		uint32(configMFD), ignorablePodNames, nil, force) //nolint:gosec // migrate-fill-delay is bounded by uint32 range
}

// isPreviewFeaturesUpdated reports whether the pod's server container is running with
// different --preview args than the spec now requires.
func isPreviewFeaturesUpdated(desiredArgs []string, pod *corev1.Pod) bool {
	serverContainer := getContainer(pod.Spec.Containers, asdbv1.AerospikeServerContainerName)
	if serverContainer == nil {
		return false
	}

	return !slices.Equal(serverContainer.Args, desiredArgs)
}

// isAnyPodSpecUpdated checks if any pod spec has been updated indirectly based on
// aerospikeConfig or aerospikeNetworkPolicy change
func (r *SingleClusterReconciler) isAnyPodSpecUpdated(ctx context.Context, rackState *RackState,
	pod *corev1.Pod) (bool, error) {
	// Creating a local copy of the statefulset to avoid modifying the original object
	sts, err := r.getSTS(ctx, rackState)
	if err != nil {
		return false, err
	}

	// Currently just checking the server container ports, but can be extended to other fields as needed
	return r.checkForPortsUpdate(sts, pod)
}

func (r *SingleClusterReconciler) checkForPortsUpdate(sts *appsv1.StatefulSet, pod *corev1.Pod,
) (bool, error) {
	r.updateSTSPorts(sts)

	stsServerContainer := getContainer(sts.Spec.Template.Spec.Containers, asdbv1.AerospikeServerContainerName)
	serverContainer := getContainer(pod.Spec.Containers, asdbv1.AerospikeServerContainerName)

	if serverContainer == nil || stsServerContainer == nil {
		return false, fmt.Errorf(
			"server container not found in Pod %s or StatefulSet %s",
			utils.GetNamespacedNameString(pod), utils.GetNamespacedNameString(sts),
		)
	}

	desiredContainerPortsMap := make(map[string]corev1.ContainerPort, len(stsServerContainer.Ports))
	for _, port := range stsServerContainer.Ports {
		desiredContainerPortsMap[port.Name] = port
	}

	currentContainerPortsMap := make(map[string]corev1.ContainerPort, len(serverContainer.Ports))
	for _, port := range serverContainer.Ports {
		currentContainerPortsMap[port.Name] = port
	}

	for name, desiredPort := range desiredContainerPortsMap {
		if _, ok := currentContainerPortsMap[name]; !ok {
			return true, nil
		}

		currentPort := currentContainerPortsMap[name]
		// Check for
		// 1. Container port change
		// 2. Host port change from 0 to non-zero (indicating a change from not exposed to exposed)
		// Ignore the case where host Port is disabled (0).
		if desiredPort.ContainerPort != currentPort.ContainerPort ||
			(desiredPort.HostPort != 0 && currentPort.HostPort == 0) {
			r.Log.Info(
				"Pod spec is updated, container port changed",
				"pod", utils.GetNamespacedName(pod), "desiredPort", desiredPort, "currentPort", currentPort,
			)

			return true, nil
		}

		// remove same port from currentContainerPortsMap
		delete(currentContainerPortsMap, name)
	}

	// If any port is left in currentContainerPortsMap, it means that the port was removed
	// If the removed port is a TLS port, we need to restart the pod as it indicates a change in Readiness TCP port.
	if _, ok := currentContainerPortsMap[asdbv1.ServiceTLSPortName]; ok {
		r.Log.Info("Aerospike readiness tcp port changed. Need rolling restart")

		return true, nil
	}

	return false, nil
}
