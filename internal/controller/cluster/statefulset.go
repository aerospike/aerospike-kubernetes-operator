package cluster

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	webhookv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/internal/webhook/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	lib "github.com/aerospike/aerospike-management-lib"
)

const (
	// aerospike-operator- is the prefix set in config/default/kustomization.yaml file.
	// Need to modify this name if prefix is changed in yaml file
	aeroClusterServiceAccountName string = "aerospike-operator-controller-manager"

	// This storage path annotation is added in pvc to make reverse association with storage.volume.path
	// while deleting pvc
	storageVolumeAnnotationKey       = "storage-volume"
	storageVolumeLegacyAnnotationKey = "storage-path"

	confDirName                = "confdir"
	initConfDirName            = "initconfigs"
	podServiceAccountMountPath = "/var/run/secrets/kubernetes.io/serviceaccount"
)

type PortInfo struct {
	connectionType string
	configParam    string
	exposedOnHost  bool
}

var defaultContainerPorts = map[string]PortInfo{
	asdbv1.ServicePortName: {
		connectionType: asdbv1.ConfKeyNetworkService,
		configParam:    asdbv1.ConfKeyPort,
		exposedOnHost:  true,
	},
	asdbv1.ServiceTLSPortName: {
		connectionType: asdbv1.ConfKeyNetworkService,
		configParam:    asdbv1.ConfKeyTLSPort,
		exposedOnHost:  true,
	},
	asdbv1.FabricPortName: {
		connectionType: asdbv1.ConfKeyNetworkFabric,
		configParam:    asdbv1.ConfKeyPort,
	},
	asdbv1.FabricTLSPortName: {
		connectionType: asdbv1.ConfKeyNetworkFabric,
		configParam:    asdbv1.ConfKeyTLSPort,
	},
	asdbv1.HeartbeatPortName: {
		connectionType: asdbv1.ConfKeyNetworkHeartbeat,
		configParam:    asdbv1.ConfKeyPort,
	},
	asdbv1.HeartbeatTLSPortName: {
		connectionType: asdbv1.ConfKeyNetworkHeartbeat,
		configParam:    asdbv1.ConfKeyTLSPort,
	},
	asdbv1.InfoPortName: {
		connectionType: asdbv1.ConfKeyNetworkInfo,
		configParam:    asdbv1.ConfKeyPort,
		exposedOnHost:  true,
	},
	asdbv1.AdminPortName: {
		connectionType: asdbv1.ConfKeyNetworkAdmin,
		configParam:    asdbv1.ConfKeyPort,
		exposedOnHost:  true,
	},
	asdbv1.AdminTLSPortName: {
		connectionType: asdbv1.ConfKeyNetworkAdmin,
		configParam:    asdbv1.ConfKeyTLSPort,
		exposedOnHost:  true,
	},
}

func (r *SingleClusterReconciler) createSTS(
	ctx context.Context, namespacedName types.NamespacedName, rackState *RackState,
) (*appsv1.StatefulSet, error) {
	replicas := rackState.Size

	r.Log.Info("Create StatefulSet for AerospikeCluster", "size", replicas)

	ports := getSTSContainerPort(
		r.aeroCluster.Spec.PodSpec.MultiPodPerHost,
		r.aeroCluster.Spec.AerospikeConfig,
		&r.aeroCluster.Spec.AerospikeNetworkPolicy,
	)

	operatorDefinedLabels := utils.LabelsForAerospikeClusterRack(
		r.aeroCluster.Name, rackState.Rack.ID, rackState.Rack.Revision,
	)

	st := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      namespacedName.Name,
			Namespace: namespacedName.Namespace,
			Labels:    operatorDefinedLabels,
		},
		Spec: appsv1.StatefulSetSpec{
			PodManagementPolicy: appsv1.ParallelPodManagement,
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.OnDeleteStatefulSetStrategyType,
			},
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: operatorDefinedLabels,
			},
			ServiceName: r.aeroCluster.Name,
			Template: corev1.PodTemplateSpec{

				ObjectMeta: metav1.ObjectMeta{
					Labels: operatorDefinedLabels,
				},
				Spec: corev1.PodSpec{
					ServiceAccountName: aeroClusterServiceAccountName,
					// TerminationGracePeriodSeconds: &int64(30),
					InitContainers: []corev1.Container{
						{
							Name:            asdbv1.AerospikeInitContainerName,
							Image:           asdbv1.GetAerospikeInitContainerImage(r.aeroCluster),
							ImagePullPolicy: corev1.PullIfNotPresent,
							VolumeMounts:    getDefaultAerospikeInitContainerVolumeMounts(),
							Env:             r.initContainerEnv(namespacedName.Name),
						},
					},

					Containers: []corev1.Container{
						{
							Name:            asdbv1.AerospikeServerContainerName,
							Image:           r.aeroCluster.Spec.Image,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports:           ports,
							Env:             r.podEnv(),
							VolumeMounts:    getDefaultAerospikeContainerVolumeMounts(),
							ReadinessProbe:  r.getReadinessProbe(),
						},
					},
					Volumes: getDefaultSTSVolumes(r.aeroCluster, rackState),
				},
			},
		},
	}

	r.updateSTSFromPodSpec(st, rackState)

	// TODO: Add validation. device, file, both should not exist in same storage class
	r.updateSTSStorage(st, rackState)

	// Set AerospikeCluster instance as the owner and controller
	if err := controllerutil.SetControllerReference(
		r.aeroCluster, st, r.Scheme,
	); err != nil {
		return nil, err
	}

	if err := r.Create(ctx, st, common.CreateOption); err != nil {
		return nil, fmt.Errorf("create StatefulSet %s: %w", utils.GetNamespacedNameString(st), err)
	}

	r.Log.Info(
		"Created new StatefulSet", "statefulSet", utils.GetNamespacedName(st),
	)

	if err := r.waitForSTSToBeReady(ctx, st, nil); err != nil {
		return st, fmt.Errorf(
			"wait for StatefulSet %s to be ready: %w", utils.GetNamespacedNameString(st), err,
		)
	}

	return r.getSTS(ctx, rackState)
}

func (r *SingleClusterReconciler) getReadinessProbe() *corev1.Probe {
	var readinessPort *int32

	if _, tlsPort := asdbv1.GetTLSNameAndPort(r.aeroCluster.Spec.AerospikeConfig, asdbv1.ServicePortName); tlsPort != nil {
		readinessPort = tlsPort
	} else {
		readinessPort = asdbv1.GetServicePort(r.aeroCluster.Spec.AerospikeConfig)
	}

	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.IntOrString{
					Type:   intstr.Int,
					IntVal: *readinessPort,
				},
			},
		},
		InitialDelaySeconds: 2,
		PeriodSeconds:       5,
	}
}

func (r *SingleClusterReconciler) deleteSTS(ctx context.Context, st *appsv1.StatefulSet) error {
	r.Log.Info("Delete StatefulSet", "namespace", st.Namespace, "name", st.Name)
	// No need to do cleanup pods after deleting sts
	// It is only deleted while its creation is failed
	// While doing rackRemove, we call scaleDown to 0 so that will do cleanup
	return r.Delete(ctx, st)
}

// podStatusMaxRetry and podStatusRetryInterval control the polling behaviour of
// waitForSTSPodsServerReady and waitForSTSToBeReady. They are package-level
// variables (rather than local constants) so that unit tests can set them to
// small values and avoid multi-minute sleeps.
var (
	podStatusMaxRetry      = 18
	podStatusRetryInterval = time.Second * 10
)

func (r *SingleClusterReconciler) waitForSTSPodsServerReady(
	ctx context.Context, st *appsv1.StatefulSet, ignorablePodNames sets.Set[string],
) error {
	r.Log.Info(
		"Waiting for server Container to be ready across all Pods of StatefulSet",
		"statefulSet", utils.GetNamespacedName(st),
		"maxWaitTimePerPod", podStatusRetryInterval*time.Duration(podStatusMaxRetry),
	)

	for podIndex := int32(0); podIndex < *st.Spec.Replicas; podIndex++ {
		podName := getSTSPodName(st.Name, podIndex)

		if ignorablePodNames.Has(podName) {
			continue
		}

		pod := &corev1.Pod{}

		// Wait up to 10s for the pod object to appear.
		for i := 0; i < 5; i++ {
			if err := r.Get(
				ctx,
				types.NamespacedName{Name: podName, Namespace: st.Namespace},
				pod,
			); err == nil {
				break
			}

			time.Sleep(time.Second * 2)
		}

		var isReady bool

		for i := 0; i < podStatusMaxRetry; i++ {
			r.Log.V(1).Info("Checking Aerospike server container ready", "pod", utils.NamespacedName(st.Namespace, podName))

			if err := r.Get(
				ctx,
				types.NamespacedName{Name: podName, Namespace: st.Namespace},
				pod,
			); err != nil {
				return fmt.Errorf("get Pod %s: %w", utils.NamespacedName(st.Namespace, podName), err)
			}

			if podState := utils.CheckServerFailedWithGrace(pod, false); podState.State == utils.PodFailed {
				return fmt.Errorf("server container in Pod %s failed: %s",
					utils.NamespacedName(st.Namespace, podName), podState.Reason)
			}

			if utils.IsAerospikeServerReady(pod) {
				isReady = true

				r.Log.Info("Aerospike server container is ready", "pod", utils.GetNamespacedName(pod))

				break
			}

			time.Sleep(podStatusRetryInterval)
		}

		if !isReady {
			return fmt.Errorf("pod %s not ready yet — server container not ready, containerStatuses: %v: %w",
				utils.NamespacedName(st.Namespace, podName), pod.Status.ContainerStatuses, common.ErrStatefulSetNotReady)
		}
	}

	return r.waitForSTSReplicasConverged(ctx, st)
}

func (r *SingleClusterReconciler) waitForSTSToBeReady(
	ctx context.Context, st *appsv1.StatefulSet, ignorablePodNames sets.Set[string],
) error {
	r.Log.Info(
		"Waiting for StatefulSet to be ready", "waitTimePerPod",
		podStatusRetryInterval*time.Duration(podStatusMaxRetry),
	)

	var podIndex int32
	for podIndex = 0; podIndex < *st.Spec.Replicas; podIndex++ {
		podName := getSTSPodName(st.Name, podIndex)
		if ignorablePodNames.Has(podName) {
			continue
		}

		var isReady bool

		pod := &corev1.Pod{}

		// Wait for 10 sec to pod to get started
		for i := 0; i < 5; i++ {
			if err := r.Get(
				ctx,
				types.NamespacedName{Name: podName, Namespace: st.Namespace},
				pod,
			); err == nil {
				break
			}

			time.Sleep(time.Second * 2)
		}

		// Wait for pod to get ready
		for i := 0; i < podStatusMaxRetry; i++ {
			r.Log.V(1).Info(
				"Check StatefulSet Pod running and ready", "pod", utils.NewNamespacedName(st.Namespace, podName),
			)

			if err := r.Get(
				ctx,
				types.NamespacedName{Name: podName, Namespace: st.Namespace},
				pod,
			); err != nil {
				return fmt.Errorf(
					"get StatefulSet pod %s: %w", utils.NamespacedName(st.Namespace, podName), err,
				)
			}

			if err := utils.CheckPodFailed(pod); err != nil {
				return fmt.Errorf("pod %s failed: %w",
					utils.NamespacedName(st.Namespace, podName), err)
			}

			if utils.IsPodRunningAndReady(pod) {
				isReady = true

				r.Log.Info("Pod is running and ready", "pod", utils.GetNamespacedName(pod))

				break
			}

			time.Sleep(podStatusRetryInterval)
		}

		if !isReady {
			return fmt.Errorf("pod %s not ready yet — resource not ready, conditions: %v: %w",
				utils.GetNamespacedNameString(pod), pod.Status.Conditions, common.ErrStatefulSetNotReady)
		}
	}

	// Check for statefulset at the end,
	// if we check before pods then we would not know status of individual pods
	if err := r.waitForSTSReplicasConverged(ctx, st); err != nil {
		return err
	}

	r.Log.Info("StatefulSet is ready")

	return nil
}

// waitForSTSReplicasConverged polls until st.Status.Replicas matches
// st.Spec.Replicas, ensuring the K8s STS controller has accounted for all
// replicas before the caller proceeds.
func (r *SingleClusterReconciler) waitForSTSReplicasConverged(
	ctx context.Context, st *appsv1.StatefulSet,
) error {
	const (
		stsStatusMaxRetry      = 10
		stsStatusRetryInterval = time.Second * 2
	)

	for i := 0; i < stsStatusMaxRetry; i++ {
		if err := r.Get(
			ctx,
			types.NamespacedName{Name: st.Name, Namespace: st.Namespace},
			st,
		); err != nil {
			return fmt.Errorf("get StatefulSet %s while checking replica status: %w",
				utils.GetNamespacedNameString(st), err)
		}

		if *st.Spec.Replicas == st.Status.Replicas {
			return nil
		}

		r.Log.V(1).Info(
			"StatefulSet spec.replicas not matching status.replicas, retrying",
			"statefulSet", utils.GetNamespacedName(st),
			"specReplicas", *st.Spec.Replicas,
			"statusReplicas", st.Status.Replicas,
		)

		time.Sleep(stsStatusRetryInterval)
	}

	return fmt.Errorf("StatefulSet %s status.replicas did not converge to spec.replicas (%d)",
		utils.GetNamespacedNameString(st), *st.Spec.Replicas)
}

func (r *SingleClusterReconciler) getSTS(ctx context.Context, rackState *RackState) (*appsv1.StatefulSet, error) {
	found := &appsv1.StatefulSet{}
	if err := r.Get(
		ctx,
		utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster,
			utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision)),
		found,
	); err != nil {
		return nil, err
	}

	return found, nil
}

func (r *SingleClusterReconciler) createSTSConfigMap(
	ctx context.Context, namespacedName types.NamespacedName, rack *asdbv1.Rack,
) error {
	r.Log.Info("Creating a new ConfigMap for StatefulSet")

	confMap := &corev1.ConfigMap{}

	err := r.Get(
		ctx, types.NamespacedName{
			Name: namespacedName.Name, Namespace: namespacedName.Namespace,
		}, confMap,
	)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			// build the aerospike config file based on the current spec
			var configMapData map[string]string

			configMapData, err = r.createConfigMapData(ctx, rack)
			if err != nil {
				return fmt.Errorf("build dotConfig from map: %w", err)
			}

			ls := utils.LabelsForAerospikeCluster(r.aeroCluster.Name)

			// return a configmap object containing aerospikeConfig
			confMap = &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      namespacedName.Name,
					Labels:    ls,
					Namespace: namespacedName.Namespace,
				},
				Data: configMapData,
			}

			// Set AerospikeCluster instance as the owner and controller
			err = controllerutil.SetControllerReference(
				r.aeroCluster, confMap, r.Scheme,
			)
			if err != nil {
				return err
			}

			if err = r.Create(
				ctx, confMap, common.CreateOption,
			); err != nil {
				return fmt.Errorf(
					"create ConfigMap %s: %w", namespacedName, err,
				)
			}

			r.Log.Info(
				"Created new ConfigMap", "configMap", utils.GetNamespacedName(confMap),
			)

			return nil
		}

		return err
	}

	r.Log.Info(
		"ConfigMap already exists for StatefulSet - using existing ConfigMap",
		"name", utils.NamespacedName(confMap.Namespace, confMap.Name),
	)

	// Update existing configmap as it might not be current.
	configMapData, err := r.createConfigMapData(ctx, rack)
	if err != nil {
		return fmt.Errorf("build ConfigMap data: %w", err)
	}

	// Replace config map data if differs since we are supposed to create a new config map.
	if reflect.DeepEqual(confMap.Data, configMapData) {
		return nil
	}

	r.Log.Info(
		"Updating existed ConfigMap",
		"name", utils.NamespacedName(confMap.Namespace, confMap.Name),
	)

	confMap.Data = configMapData

	if err := r.Update(
		ctx, confMap, common.UpdateOption,
	); err != nil {
		return fmt.Errorf("update ConfigMap %s: %w", utils.NamespacedName(confMap.Namespace, confMap.Name), err)
	}

	return nil
}

func (r *SingleClusterReconciler) updateSTSConfigMap(
	ctx context.Context, namespacedName types.NamespacedName, rack *asdbv1.Rack,
) error {
	r.Log.Info("Updating ConfigMap", "configMap", utils.NewNamespacedName(namespacedName.Namespace, namespacedName.Name))

	confMap := &corev1.ConfigMap{}
	if err := r.Get(ctx, namespacedName, confMap); err != nil {
		return err
	}

	// build the aerospike config file based on the current spec
	configMapData, err := r.createConfigMapData(ctx, rack)
	if err != nil {
		return fmt.Errorf(
			"build dotConfig from map for rack %d: %w",
			rack.ID, err,
		)
	}

	// Overwrite only spec based keys. Do not touch other keys like pod metadata.
	for k, v := range configMapData {
		confMap.Data[k] = v
	}

	if err := r.Update(
		ctx, confMap, common.UpdateOption,
	); err != nil {
		return fmt.Errorf("update ConfigMap %s: %w", namespacedName, err)
	}

	return nil
}

// isPodUpgraded checks if all containers in the pod have images from the
// cluster spec.
func (r *SingleClusterReconciler) isPodUpgraded(pod *corev1.Pod) bool {
	if !utils.IsPodRunningAndReady(pod) {
		return false
	}

	return r.isPodOnDesiredImage(pod, false)
}

// isParkedPodUpgrade reports whether deleting a parked pod changes its image. It compares with the StatefulSet
// template, which the replacement pod is created from; the template may still differ from spec.image here.
func (r *SingleClusterReconciler) isParkedPodUpgrade(
	ctx context.Context, rackState *RackState, pod *corev1.Pod,
) bool {
	sts, err := r.getSTS(ctx, rackState)
	if err != nil {
		r.Log.V(1).Info("Failed to get StatefulSet, comparing parked Pod with spec image instead",
			"pod", utils.GetNamespacedName(pod), "error", err)

		return !r.isPodOnDesiredImage(pod, false)
	}

	return !podImagesMatchTemplate(pod, &sts.Spec.Template.Spec)
}

// podImagesMatchTemplate reports whether the pod's container images match the template.
// aerospike-init and containers missing from the template are ignored.
func podImagesMatchTemplate(pod *corev1.Pod, template *corev1.PodSpec) bool {
	match := func(podContainers, templateContainers []corev1.Container) bool {
		for idx := range podContainers {
			podContainer := &podContainers[idx]
			if podContainer.Name == asdbv1.AerospikeInitContainerName {
				continue
			}

			templateContainer := getContainer(templateContainers, podContainer.Name)
			if templateContainer != nil && !utils.IsImageEqual(podContainer.Image, templateContainer.Image) {
				return false
			}
		}

		return true
	}

	return match(pod.Spec.Containers, template.Containers) && match(pod.Spec.InitContainers, template.InitContainers)
}

// isPodOnDesiredImage indicates if the pod is ready and on desired images for
// all containers.
func (r *SingleClusterReconciler) isPodOnDesiredImage(
	pod *corev1.Pod, logChanges bool,
) bool {
	return r.allContainersAreOnDesiredImages(
		r.aeroCluster,
		pod.Name, pod.Spec.Containers, logChanges,
	) &&
		r.allContainersAreOnDesiredImages(
			r.aeroCluster,
			pod.Name, pod.Spec.InitContainers,
			logChanges,
		)
}

func (r *SingleClusterReconciler) allContainersAreOnDesiredImages(
	aeroCluster *asdbv1.AerospikeCluster, podName string,
	containers []corev1.Container, logChanges bool,
) bool {
	for idx := range containers {
		container := &containers[idx]

		desiredImage, err := utils.GetDesiredImage(aeroCluster, container.Name)
		if err != nil {
			// Maybe a deleted sidecar. Ignore.
			continue
		}

		// TODO: Should we check status here?
		// status may not be ready due to any bad config (e.g. bad podSpec).
		// Due to this check, flow will be stuck at this place (upgradeImage)
		// status := getPodContainerStatus(pod, ps.Name)
		// if status == nil || !status.Ready || !IsImageEqual(ps.Image, desiredImage) {
		// 	return false
		// }
		if !utils.IsImageEqual(container.Image, desiredImage) {
			if container.Name == asdbv1.AerospikeInitContainerName {
				if logChanges {
					r.Log.Info(
						"Ignoring change to Aerospike Init Image", "pod",
						podName, "container", container.Name, "currentImage",
						container.Image, "desiredImage", desiredImage,
					)
				}

				continue
			}

			if logChanges {
				r.Log.Info(
					"Found container for upgrading/downgrading in Pod", "pod",
					podName, "container", container.Name, "currentImage",
					container.Image, "desiredImage", desiredImage,
				)
			}

			return false
		}
	}

	return true
}

// Called while creating new cluster and also during rolling restart.
// Note: STS podSpec must be updated before updating storage
func (r *SingleClusterReconciler) updateSTSStorage(
	st *appsv1.StatefulSet, rackState *RackState,
) {
	r.updateSTSPVStorage(st, rackState)
	r.updateSTSNonPVStorage(st, rackState)

	// Sort volume attachments so that overlapping paths do not shadow each other.
	// For e.g. mount for /etc/ should be listed before mount for /etc/aerospike
	// otherwise /etc/aerospike will get shadowed.
	sortContainerVolumeAttachments(st.Spec.Template.Spec.InitContainers)
	sortContainerVolumeAttachments(st.Spec.Template.Spec.Containers)
}

func (r *SingleClusterReconciler) updateSTSPorts(
	st *appsv1.StatefulSet,
) {
	ports := getSTSContainerPort(
		r.aeroCluster.Spec.PodSpec.MultiPodPerHost,
		r.aeroCluster.Spec.AerospikeConfig,
		&r.aeroCluster.Spec.AerospikeNetworkPolicy,
	)

	st.Spec.Template.Spec.Containers[0].Ports = ports
}

func sortContainerVolumeAttachments(containers []corev1.Container) {
	for idx := range containers {
		sort.Slice(
			containers[idx].VolumeMounts, func(p, q int) bool {
				return containers[idx].VolumeMounts[p].MountPath < containers[idx].VolumeMounts[q].MountPath
			},
		)

		sort.Slice(
			containers[idx].VolumeDevices, func(p, q int) bool {
				return containers[idx].VolumeDevices[p].DevicePath < containers[idx].VolumeDevices[q].DevicePath
			},
		)
	}
}

// updateSTS updates the statefulset to match the spec. It is idempotent.
func (r *SingleClusterReconciler) updateSTS(
	ctx context.Context, statefulSet *appsv1.StatefulSet, rackState *RackState,
) error {
	// Update settings from pod spec.
	r.updateSTSFromPodSpec(statefulSet, rackState)

	// Updating ports when switching between tls and non-tls.
	r.updateSTSPorts(statefulSet)

	// Update the images for all containers from the spec.
	// Our Pod Spec does not contain image for the Aerospike Server
	// Container.
	r.updateContainerImages(statefulSet)

	// Updates the readiness probe TCP Port if changed for the aerospike server container
	r.updateReadinessProbe(statefulSet)

	// This should be called before updating storage
	r.initializeSTSStorage(statefulSet, rackState)

	// TODO: Add validation. device, file, both should not exist in same storage class
	r.updateSTSStorage(statefulSet, rackState)

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		found, err := r.getSTS(ctx, rackState)
		if err != nil {
			return err
		}

		// Save the updated stateful set.
		found.Spec = statefulSet.Spec

		return r.Update(ctx, found, common.UpdateOption)
	}); err != nil {
		return fmt.Errorf(
			"update StatefulSet %s: %w",
			utils.GetNamespacedNameString(statefulSet),
			err,
		)
	}

	r.Log.V(1).Info(
		"Saved StatefulSet", "statefulSet", utils.GetNamespacedName(statefulSet),
	)

	return nil
}

// Returns external storage devices and the corresponding source
// that have been attached to the containers directly.
// Devices that are attached to containers and not present in aerospike config spec
// as well status are considered as external devices.
func (r *SingleClusterReconciler) getExternalStorageDevices(
	container *corev1.Container, rackState *RackState, stSpecVolumes []corev1.Volume,
) ([]corev1.VolumeDevice, []corev1.Volume) {
	var (
		externalDevices  []corev1.VolumeDevice
		volumesForDevice []corev1.Volume
	)

	rackStatusVolumes := r.getRackStatusVolumes(rackState)

	for _, volumeDevice := range container.VolumeDevices {
		volumeInSpec := getStorageVolume(rackState.Rack.Storage.Volumes, volumeDevice.Name)
		volumeInStatus := getStorageVolume(rackStatusVolumes, volumeDevice.Name)

		if volumeInSpec == nil && volumeInStatus == nil {
			externalDevices = append(externalDevices, volumeDevice)

			for idx := range stSpecVolumes {
				volume := stSpecVolumes[idx]
				if volume.Name == volumeDevice.Name {
					volumesForDevice = append(volumesForDevice, volume)
				}
			}
		}
	}

	return externalDevices, volumesForDevice
}

// Returns external volume mounts and the corresponding source
// that have been mounted to the containers directly.
// Volumes that are mounted to containers and not present in aerospike config spec
// as well status and are not one of the default volume mounts
// are considered as external Volumes.
func (r *SingleClusterReconciler) getExternalStorageMounts(
	container *corev1.Container, rackState *RackState, stSpecVolumes []corev1.Volume,
) ([]corev1.VolumeMount, []corev1.Volume) {
	var (
		externalMounts   []corev1.VolumeMount
		volumesForMounts []corev1.Volume
	)

	rackStatusVolumes := r.getRackStatusVolumes(rackState)

	for _, volumeMount := range container.VolumeMounts {
		volumeInSpec := getStorageVolume(rackState.Rack.Storage.Volumes, volumeMount.Name)
		volumeInStatus := getStorageVolume(rackStatusVolumes, volumeMount.Name)
		volumeInDefault := getContainerVolumeMount(getDefaultAerospikeInitContainerVolumeMounts(), volumeMount.Name)

		if volumeInSpec == nil && volumeInStatus == nil && volumeInDefault == nil {
			externalMounts = append(externalMounts, volumeMount)

			for idx := range stSpecVolumes {
				volume := stSpecVolumes[idx]
				if volume.Name == volumeMount.Name {
					volumesForMounts = append(volumesForMounts, volume)
				}
			}
		}
	}

	return externalMounts, volumesForMounts
}

func (r *SingleClusterReconciler) updateSTSPVStorage(
	st *appsv1.StatefulSet, rackState *RackState,
) {
	volumes := webhookv1.GetPVsVolumesFromStorage(&rackState.Rack.Storage)
	workDir := asdbv1.GetWorkDirectory(rackState.Rack.AerospikeConfig)

	for idx := range volumes {
		volume := &volumes[idx]
		initContainerAttachments, containerAttachments := getFinalVolumeAttachmentsForVolume(volume, workDir)

		switch volume.Source.PersistentVolume.VolumeMode {
		case corev1.PersistentVolumeBlock:
			initContainerVolumePathPrefix := "/workdir/block-volumes"

			r.Log.V(1).Info("Added volume device for volume", "volume", volume)

			addVolumeDeviceInContainer(
				volume.Name, initContainerAttachments,
				st.Spec.Template.Spec.InitContainers,
				initContainerVolumePathPrefix,
			)
			addVolumeDeviceInContainer(
				volume.Name, containerAttachments,
				st.Spec.Template.Spec.Containers, "",
			)
		case corev1.PersistentVolumeFilesystem:
			initContainerVolumePathPrefix := "/workdir/filesystem-volumes"

			r.Log.V(1).Info("Added volume mount for volume", "volume", volume)

			addVolumeMountInContainer(
				volume.Name, initContainerAttachments,
				st.Spec.Template.Spec.InitContainers,
				initContainerVolumePathPrefix,
			)
			addVolumeMountInContainer(
				volume.Name, containerAttachments,
				st.Spec.Template.Spec.Containers, "",
			)
		default:
			// Should never come here
			continue
		}

		pvc := createPVCForVolumeAttachment(r.aeroCluster, volume)

		if !containsElement(st.Spec.VolumeClaimTemplates, &pvc) {
			st.Spec.VolumeClaimTemplates = append(
				st.Spec.VolumeClaimTemplates, pvc,
			)

			r.Log.V(1).Info("Added PVC for volume",
				"persistentVolumeClaim", utils.GetNamespacedName(&pvc),
				"volume", volume.Name,
			)
		}
	}
}

func containsElement(claims []corev1.PersistentVolumeClaim, query *corev1.PersistentVolumeClaim) bool {
	for idx := range claims {
		if claims[idx].Name == query.Name {
			return true
		}
	}

	return false
}

func (r *SingleClusterReconciler) updateSTSNonPVStorage(
	st *appsv1.StatefulSet, rackState *RackState,
) {
	volumes := webhookv1.GetNonPVsVolumesFromStorage(&rackState.Rack.Storage)
	initContainerVolumePathPrefix := "/workdir/filesystem-volumes"
	workDir := asdbv1.GetWorkDirectory(rackState.Rack.AerospikeConfig)

	for idx := range volumes {
		volume := &volumes[idx]
		initContainerAttachments, containerAttachments := getFinalVolumeAttachmentsForVolume(volume, workDir)

		r.Log.V(1).Info(
			"Added volume mount in StatefulSet Pod containers for volume",
			"volume", volume,
		)

		// Add volumeMount in statefulSet pod containers for volume
		addVolumeMountInContainer(
			volume.Name, initContainerAttachments,
			st.Spec.Template.Spec.InitContainers, initContainerVolumePathPrefix,
		)
		addVolumeMountInContainer(
			volume.Name, containerAttachments, st.Spec.Template.Spec.Containers,
			"",
		)

		// Add volume in statefulSet template
		k8sVolume := createVolumeForVolumeAttachment(volume)
		st.Spec.Template.Spec.Volumes = append(
			st.Spec.Template.Spec.Volumes, k8sVolume,
		)
	}
}

func (r *SingleClusterReconciler) updateSTSSchedulingPolicy(
	st *appsv1.StatefulSet, rackState *RackState,
) {
	affinity := &corev1.Affinity{}

	// Use rack affinity, if given
	if rackState.Rack.PodSpec.Affinity != nil {
		affinity = lib.DeepCopy(rackState.Rack.PodSpec.Affinity).(*corev1.Affinity)
	} else if r.aeroCluster.Spec.PodSpec.Affinity != nil {
		affinity = lib.DeepCopy(r.aeroCluster.Spec.PodSpec.Affinity).(*corev1.Affinity)
	}

	// Set our rules in PodAntiAffinity
	// only enable in production, so it can be used in 1 node clusters while debugging (minikube)
	if !asdbv1.GetBool(r.aeroCluster.Spec.PodSpec.MultiPodPerHost) {
		if affinity.PodAntiAffinity == nil {
			affinity.PodAntiAffinity = &corev1.PodAntiAffinity{}
		}

		antiAffinityLabels := utils.LabelsForPodAntiAffinity(r.aeroCluster.Name)

		r.Log.Info("Adding pod affinity rules for StatefulSet Pod")

		antiAffinity := &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: antiAffinityLabels,
					},
					TopologyKey: corev1.LabelHostname,
				},
			},
		}

		affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
			affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			antiAffinity.RequiredDuringSchedulingIgnoredDuringExecution...,
		)
	}

	// Set our rules in NodeAffinity
	var matchExpressions []corev1.NodeSelectorRequirement

	if rackState.Rack.Zone != "" {
		matchExpressions = append(
			matchExpressions, corev1.NodeSelectorRequirement{
				Key:      "topology.kubernetes.io/zone",
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{rackState.Rack.Zone},
			},
		)
	}

	if rackState.Rack.Region != "" {
		matchExpressions = append(
			matchExpressions, corev1.NodeSelectorRequirement{
				Key:      "topology.kubernetes.io/region",
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{rackState.Rack.Region},
			},
		)
	}

	if rackState.Rack.RackLabel != "" {
		matchExpressions = append(
			matchExpressions, corev1.NodeSelectorRequirement{
				Key:      "aerospike.com/rack-label",
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{rackState.Rack.RackLabel},
			},
		)
	}

	if rackState.Rack.NodeName != "" {
		matchExpressions = append(
			matchExpressions, corev1.NodeSelectorRequirement{
				Key:      corev1.LabelHostname,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{rackState.Rack.NodeName},
			},
		)
	}

	if len(r.aeroCluster.Spec.K8sNodeBlockList) > 0 {
		matchExpressions = append(
			matchExpressions, corev1.NodeSelectorRequirement{
				Key:      corev1.LabelHostname,
				Operator: corev1.NodeSelectorOpNotIn,
				Values:   r.aeroCluster.Spec.K8sNodeBlockList,
			},
		)
	}

	if len(matchExpressions) != 0 {
		if affinity.NodeAffinity == nil {
			affinity.NodeAffinity = &corev1.NodeAffinity{}
		}

		selector := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution

		if selector == nil || len(selector.NodeSelectorTerms) == 0 {
			ns := &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: matchExpressions,
					},
				},
			}
			affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = ns
		} else {
			for idx := range selector.NodeSelectorTerms {
				selector.NodeSelectorTerms[idx].MatchExpressions = append(
					selector.NodeSelectorTerms[idx].MatchExpressions,
					matchExpressions...,
				)
			}
		}
	}

	st.Spec.Template.Spec.Affinity = affinity

	// Use rack nodeSelector, if given
	if len(rackState.Rack.PodSpec.NodeSelector) != 0 {
		st.Spec.Template.Spec.NodeSelector = rackState.Rack.PodSpec.NodeSelector
	} else {
		st.Spec.Template.Spec.NodeSelector = r.aeroCluster.Spec.PodSpec.NodeSelector
	}

	// Use rack tolerations, if given
	if len(rackState.Rack.PodSpec.Tolerations) != 0 {
		st.Spec.Template.Spec.Tolerations = rackState.Rack.PodSpec.Tolerations
	} else {
		st.Spec.Template.Spec.Tolerations = r.aeroCluster.Spec.PodSpec.Tolerations
	}
}

// Called while creating new cluster and also during rolling restart.
func (r *SingleClusterReconciler) updateSTSFromPodSpec(
	st *appsv1.StatefulSet, rackState *RackState,
) {
	defaultLabels := utils.LabelsForAerospikeClusterRack(
		r.aeroCluster.Name, rackState.Rack.ID, rackState.Rack.Revision,
	)

	r.updateSTSSchedulingPolicy(st, rackState)

	userDefinedLabels := r.aeroCluster.Spec.PodSpec.AerospikeObjectMeta.Labels
	mergedLabels := utils.MergeLabels(defaultLabels, userDefinedLabels)

	st.Spec.Template.Spec.HostNetwork = r.aeroCluster.Spec.PodSpec.HostNetwork
	st.Spec.Template.Labels = mergedLabels
	st.Spec.Template.Annotations = r.aeroCluster.Spec.PodSpec.AerospikeObjectMeta.Annotations

	st.Spec.Template.Spec.DNSPolicy = r.aeroCluster.Spec.PodSpec.DNSPolicy
	st.Spec.Template.Spec.DNSConfig = r.aeroCluster.Spec.PodSpec.DNSConfig

	st.Spec.Template.Spec.SecurityContext = r.aeroCluster.Spec.PodSpec.SecurityContext
	st.Spec.Template.Spec.ImagePullSecrets = r.aeroCluster.Spec.PodSpec.ImagePullSecrets

	st.Spec.Template.Spec.Containers =
		updateSTSContainers(
			st.Spec.Template.Spec.Containers,
			r.aeroCluster.Spec.PodSpec.Sidecars,
		)

	st.Spec.Template.Spec.InitContainers =
		updateSTSContainers(
			st.Spec.Template.Spec.InitContainers,
			r.aeroCluster.Spec.PodSpec.InitContainers,
		)

	r.updateReservedContainers(st)
}

// updateSTSContainers updates containers with custom containers from spec, maintaining order.
func updateSTSContainers(
	stsContainers []corev1.Container,
	specContainers []corev1.Container,
) []corev1.Container {
	// This will hold all the configurations of containers from STS that need to be preserved.
	// For e.g. volume mounts, volume devices for all sidecars. and full config for aerospike-init container.
	reservedContainersValues := make(map[string]corev1.Container)

	finalContainers := make([]corev1.Container, 0, len(stsContainers)+len(specContainers))

	for stsIdx := range stsContainers {
		switch stsContainers[stsIdx].Name {
		case asdbv1.AerospikeServerContainerName:
			// Keep the aerospike server container as is at 1st position.
			reservedCopy := lib.DeepCopy(&stsContainers[stsIdx]).(*corev1.Container)
			finalContainers = append(finalContainers, *reservedCopy)
		case asdbv1.AerospikeInitContainerName:
			// Keep the aerospike init container configurations as is.
			reservedContainersValues[stsContainers[stsIdx].Name] = stsContainers[stsIdx]
		default:
			// Keep only volume mounts and volume devices for sidecars.
			reservedContainersValues[stsContainers[stsIdx].Name] = corev1.Container{
				VolumeMounts:  stsContainers[stsIdx].VolumeMounts,
				VolumeDevices: stsContainers[stsIdx].VolumeDevices,
			}
		}
	}

	initContainerFound := false

	// Now process spec containers to form final containers list.
	// For any new containers (including init-container placeholder) in spec,
	// they will be added at their respective positions.
	// If init-container placeholder is removed from spec, it will be added at 1st position.
	for specIdx := range specContainers {
		specContainer := &specContainers[specIdx]

		specContainerCopy := lib.DeepCopy(specContainer).(*corev1.Container)
		if _, ok := reservedContainersValues[specContainer.Name]; ok {
			// For existing containers, preserve certain configurations.
			// For aerospike-init, preserve full config.
			// For sidecars, preserve volume mounts and volume devices.
			containerValue := reservedContainersValues[specContainer.Name]
			if specContainer.Name == asdbv1.AerospikeInitContainerName {
				specContainerCopy = lib.DeepCopy(&containerValue).(*corev1.Container)
				initContainerFound = true
			} else {
				specContainerCopy.VolumeMounts = containerValue.VolumeMounts
				specContainerCopy.VolumeDevices = containerValue.VolumeDevices
			}
		}

		finalContainers = append(finalContainers, *specContainerCopy)
	}

	if !initContainerFound {
		// Add back the init container at 1st position if it was not in specContainers
		if initContainer, ok := reservedContainersValues[asdbv1.AerospikeInitContainerName]; ok {
			finalContainers = append([]corev1.Container{initContainer}, finalContainers...)
		}
	}

	return finalContainers
}

func (r *SingleClusterReconciler) waitForAllSTSToBeReady(
	ctx context.Context, ignorablePodNames sets.Set[string]) error {
	r.Log.Info("Waiting for all cluster STSs to be ready")

	allRackIdentifiers := sets.NewString()

	statusRacks := r.aeroCluster.Status.RackConfig.Racks
	for idx := range statusRacks {
		allRackIdentifiers.Insert(utils.GetRackIdentifier(statusRacks[idx].ID, statusRacks[idx].Revision))
	}

	// Check for newly added racks also because we do not check for these racks just after they are added
	specRacks := r.aeroCluster.Spec.RackConfig.Racks
	for idx := range specRacks {
		allRackIdentifiers.Insert(utils.GetRackIdentifier(specRacks[idx].ID, specRacks[idx].Revision))
	}

	for rackIdentifier := range allRackIdentifiers {
		st := &appsv1.StatefulSet{}
		stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster, rackIdentifier)

		if err := r.Get(ctx, stsName, st); err != nil {
			if !k8serrors.IsNotFound(err) {
				return err
			}

			// Skip if a sts not found. It may have be deleted and status may not have been updated yet
			continue
		}

		if err := r.waitForSTSToBeReady(ctx, st, ignorablePodNames); err != nil {
			return err
		}
	}

	return nil
}

// waitForAllAerospikeServersReady waits for the Aerospike server container's
// ready state to be true on every non-ignorable pod across all cluster
// StatefulSets. It does NOT require sidecars or other containers to be ready.
// Pods whose names are in ignorablePodNames are skipped entirely; sidecar-failed
// pods are NOT skipped because their server containers are still reachable.
func (r *SingleClusterReconciler) waitForAllAerospikeServersReady(
	ctx context.Context, ignorablePodNames sets.Set[string]) error {
	r.Log.Info("Waiting for Aerospike server containers across all STSs to be ready")

	allRackIdentifiers := sets.NewString()

	for idx := range r.aeroCluster.Status.RackConfig.Racks {
		rack := &r.aeroCluster.Status.RackConfig.Racks[idx]
		allRackIdentifiers.Insert(utils.GetRackIdentifier(rack.ID, rack.Revision))
	}

	for idx := range r.aeroCluster.Spec.RackConfig.Racks {
		rack := &r.aeroCluster.Spec.RackConfig.Racks[idx]
		allRackIdentifiers.Insert(utils.GetRackIdentifier(rack.ID, rack.Revision))
	}

	for rackIdentifier := range allRackIdentifiers {
		st := &appsv1.StatefulSet{}
		stsName := utils.GetNamespacedNameForSTSOrConfigMap(r.aeroCluster, rackIdentifier)

		if err := r.Get(ctx, stsName, st); err != nil {
			if !k8serrors.IsNotFound(err) {
				return err
			}

			// Skip if a sts not found. It may have been deleted and status may not have been updated yet
			continue
		}

		if err := r.waitForSTSPodsServerReady(ctx, st, ignorablePodNames); err != nil {
			return err
		}
	}

	return nil
}

func (r *SingleClusterReconciler) getClusterSTSList(ctx context.Context) (
	*appsv1.StatefulSetList, error,
) {
	// List the pods for this aeroCluster's statefulset
	statefulSetList := &appsv1.StatefulSetList{}
	labelSelector := labels.SelectorFromSet(utils.LabelsForAerospikeCluster(r.aeroCluster.Name))
	listOps := &client.ListOptions{
		Namespace: r.aeroCluster.Namespace, LabelSelector: labelSelector,
	}

	if err := r.List(
		ctx, statefulSetList, listOps,
	); err != nil {
		return nil, err
	}

	return statefulSetList, nil
}

// updateContainerImages updates all container images to match the Aerospike
// Cluster Spec.
func (r *SingleClusterReconciler) updateContainerImages(statefulset *appsv1.StatefulSet) {
	updateImage := func(containers []corev1.Container) {
		for idx := range containers {
			container := &containers[idx]

			desiredImage, err := utils.GetDesiredImage(
				r.aeroCluster, container.Name,
			)
			if err != nil {
				// Maybe a deleted container or an auto-injected container like Istio.
				continue
			}

			if !utils.IsImageEqual(container.Image, desiredImage) {
				r.Log.Info(
					"Updating image in StatefulSet spec", "container",
					container.Name, "desiredImage", desiredImage,
					"currentImage", container.Image,
				)

				containers[idx].Image = desiredImage
			}
		}
	}

	updateImage(statefulset.Spec.Template.Spec.Containers)
	updateImage(statefulset.Spec.Template.Spec.InitContainers)
}

func (r *SingleClusterReconciler) updateReadinessProbe(statefulSet *appsv1.StatefulSet) {
	for idx := range statefulSet.Spec.Template.Spec.Containers {
		container := &statefulSet.Spec.Template.Spec.Containers[idx]

		if container.Name != asdbv1.AerospikeServerContainerName {
			continue
		}

		container.ReadinessProbe = r.getReadinessProbe()

		break
	}
}

func (r *SingleClusterReconciler) updateAerospikeInitContainerImage(
	ctx context.Context, statefulSet *appsv1.StatefulSet) error {
	for idx := range statefulSet.Spec.Template.Spec.InitContainers {
		container := &statefulSet.Spec.Template.Spec.InitContainers[idx]
		if container.Name != asdbv1.AerospikeInitContainerName {
			continue
		}

		desiredImage, err := utils.GetDesiredImage(
			r.aeroCluster, container.Name,
		)
		if err != nil {
			return err
		}

		if !utils.IsImageEqual(container.Image, desiredImage) {
			r.Log.Info(
				"Updating image in StatefulSet spec", "container",
				container.Name, "desiredImage", desiredImage,
				"currentImage",
				container.Image,
			)

			// Re-fetch inside RetryOnConflict so a stale resourceVersion does
			// not cause a permanent conflict error.
			nsName := types.NamespacedName{Name: statefulSet.Name, Namespace: statefulSet.Namespace}

			if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current := &appsv1.StatefulSet{}
				if err := r.Get(ctx, nsName, current); err != nil {
					return err
				}

				current.Spec.Template.Spec.InitContainers[idx].Image = desiredImage
				*statefulSet = *current

				return r.Update(ctx, current, common.UpdateOption)
			}); err != nil {
				return fmt.Errorf(
					"update StatefulSet %s: %w",
					utils.GetNamespacedNameString(statefulSet),
					err,
				)
			}

			r.Log.V(1).Info(
				"Saved StatefulSet", "statefulSet", utils.GetNamespacedName(statefulSet),
			)
		}

		break
	}

	return nil
}

func (r *SingleClusterReconciler) updateReservedContainers(st *appsv1.StatefulSet) {
	r.updateAerospikeContainer(st)
	r.updateAerospikeInitContainer(st)
}

func (r *SingleClusterReconciler) updateAerospikeContainer(st *appsv1.StatefulSet) {
	resources := r.aeroCluster.Spec.PodSpec.AerospikeContainerSpec.Resources
	if resources != nil {
		// These resources are for main aerospike container. Other sidecar can mention their own resources.
		st.Spec.Template.Spec.Containers[0].Resources = *resources
	} else {
		st.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{}
	}

	// This SecurityContext is for main aerospike container. Other sidecars can mention their own SecurityContext.
	st.Spec.Template.Spec.Containers[0].SecurityContext = r.aeroCluster.Spec.PodSpec.AerospikeContainerSpec.SecurityContext

	st.Spec.Template.Spec.Containers[0].Args = previewFeaturesArgs(r.aeroCluster.Spec.PreviewFeatures)

	// Set on update too, so a StatefulSet created by an older operator gets env vars added since.
	st.Spec.Template.Spec.Containers[0].Env = r.podEnv()
}

// previewFeaturesArgs returns the server container's --preview args for spec.previewFeatures.
// Kubernetes args REPLACES the image's Dockerfile CMD (["asd"]) while leaving the ENTRYPOINT
// (as-tini-static ... -- /entrypoint.sh) alone, so the container argv becomes
// "/entrypoint.sh --preview <features>" with no explicit "asd". The resulting argv also survives a warm restart.
// previewFeatures list is normalised to only consider unique features without accounting their sequence in the list
func previewFeaturesArgs(previewFeatures []string) []string {
	if len(previewFeatures) == 0 {
		return nil
	}

	return []string{"--preview", strings.Join(sets.List(sets.New[string](previewFeatures...)), ",")}
}

func (r *SingleClusterReconciler) updateAerospikeInitContainer(st *appsv1.StatefulSet) {
	// Find aerospike-init container by name instead of assuming index 0
	var aerospikeInitContainer *corev1.Container

	for idx := range st.Spec.Template.Spec.InitContainers {
		if st.Spec.Template.Spec.InitContainers[idx].Name == asdbv1.AerospikeInitContainerName {
			aerospikeInitContainer = &st.Spec.Template.Spec.InitContainers[idx]
			break
		}
	}

	// If not found, nothing to update
	if aerospikeInitContainer == nil {
		return
	}

	aerospikeInitContainer.Env = r.initContainerEnv(st.Name)

	var resources *corev1.ResourceRequirements
	if r.aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec != nil {
		resources = r.aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec.Resources
	}

	if resources != nil {
		// These resources are for main aerospike-init container. Other init containers can mention their own resources.
		aerospikeInitContainer.Resources = *resources
	} else {
		aerospikeInitContainer.Resources = corev1.ResourceRequirements{}
	}

	// This SecurityContext is for main aerospike-init container.
	// Other init containers can mention their own SecurityContext.
	if r.aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec != nil {
		aerospikeInitContainer.SecurityContext = r.aeroCluster.Spec.PodSpec.
			AerospikeInitContainerSpec.SecurityContext
	} else {
		aerospikeInitContainer.SecurityContext = nil
	}
}

func getDefaultAerospikeInitContainerVolumeMounts() []corev1.VolumeMount {
	return []corev1.VolumeMount{
		{
			Name:      confDirName,
			MountPath: "/etc/aerospike",
		},
		{
			Name:      initConfDirName,
			MountPath: "/configs",
		},
	}
}

func getDefaultSTSVolumes(
	aeroCluster *asdbv1.AerospikeCluster, rackState *RackState,
) []corev1.Volume {
	return []corev1.Volume{
		{
			Name: confDirName,
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		},
		{
			Name: initConfDirName,
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: utils.GetNamespacedNameForSTSOrConfigMap(
							aeroCluster, utils.GetRackIdentifier(rackState.Rack.ID, rackState.Rack.Revision),
						).Name,
					},
				},
			},
		},
	}
}

func getDefaultAerospikeContainerVolumeMounts() []corev1.VolumeMount {
	return []corev1.VolumeMount{
		{
			Name:      confDirName,
			MountPath: "/etc/aerospike",
		},
	}
}

func (r *SingleClusterReconciler) initializeSTSStorage(
	st *appsv1.StatefulSet,
	rackState *RackState,
) {
	// Initialize sts storage
	var specVolumes []corev1.Volume

	for idx := range st.Spec.Template.Spec.InitContainers {
		externalMounts, volumesForMount := r.getExternalStorageMounts(
			&st.Spec.Template.Spec.InitContainers[idx], rackState, st.Spec.Template.Spec.Volumes,
		)

		specVolumes = append(specVolumes, volumesForMount...)

		// Check by name instead of index to handle cases where aerospike-init is not at index 0
		if st.Spec.Template.Spec.InitContainers[idx].Name == asdbv1.AerospikeInitContainerName {
			st.Spec.Template.Spec.InitContainers[idx].VolumeMounts = getDefaultAerospikeInitContainerVolumeMounts()
		} else {
			st.Spec.Template.Spec.InitContainers[idx].VolumeMounts = []corev1.VolumeMount{}
		}

		// Appending external volume mounts back to the corresponding container.
		st.Spec.Template.Spec.InitContainers[idx].VolumeMounts = append(
			st.Spec.Template.Spec.InitContainers[idx].VolumeMounts, externalMounts...,
		)

		externalDevices, volumesForDevice := r.getExternalStorageDevices(
			&st.Spec.Template.Spec.InitContainers[idx], rackState, st.Spec.Template.Spec.Volumes,
		)

		specVolumes = append(specVolumes, volumesForDevice...)

		st.Spec.Template.Spec.InitContainers[idx].VolumeDevices = []corev1.VolumeDevice{}

		// Appending external devices back to the corresponding container.
		st.Spec.Template.Spec.InitContainers[idx].VolumeDevices = append(
			st.Spec.Template.Spec.InitContainers[idx].VolumeDevices, externalDevices...,
		)
	}

	for idx := range st.Spec.Template.Spec.Containers {
		externalMounts, volumesForMount := r.getExternalStorageMounts(
			&st.Spec.Template.Spec.Containers[idx], rackState, st.Spec.Template.Spec.Volumes,
		)

		specVolumes = append(specVolumes, volumesForMount...)

		if idx == 0 {
			st.Spec.Template.Spec.Containers[idx].VolumeMounts = getDefaultAerospikeContainerVolumeMounts()
		} else {
			st.Spec.Template.Spec.Containers[idx].VolumeMounts = []corev1.VolumeMount{}
		}

		// Appending external volume mounts back to the corresponding container.
		st.Spec.Template.Spec.Containers[idx].VolumeMounts = append(
			st.Spec.Template.Spec.Containers[idx].VolumeMounts, externalMounts...,
		)

		externalDevices, volumesForDevice := r.getExternalStorageDevices(
			&st.Spec.Template.Spec.Containers[idx], rackState, st.Spec.Template.Spec.Volumes,
		)

		specVolumes = append(specVolumes, volumesForDevice...)

		st.Spec.Template.Spec.Containers[idx].VolumeDevices = []corev1.VolumeDevice{}

		// Appending external devices back to the corresponding container.
		st.Spec.Template.Spec.Containers[idx].VolumeDevices = append(
			st.Spec.Template.Spec.Containers[idx].VolumeDevices, externalDevices...,
		)
	}

	st.Spec.Template.Spec.Volumes = getDefaultSTSVolumes(
		r.aeroCluster, rackState,
	)

	// Populating unique volume source to statefulSet spec storage.
	st.Spec.Template.Spec.Volumes = r.appendUniqueVolume(st.Spec.Template.Spec.Volumes, specVolumes)
}

func createPVCForVolumeAttachment(
	aeroCluster *asdbv1.AerospikeCluster, volume *asdbv1.VolumeSpec,
) corev1.PersistentVolumeClaim {
	pv := volume.Source.PersistentVolume

	var accessModes []corev1.PersistentVolumeAccessMode

	accessModes = append(accessModes, pv.AccessModes...)

	if len(accessModes) == 0 {
		accessModes = append(accessModes, "ReadWriteOnce")
	}

	// Use this path annotation while matching pvc with storage volume
	newAnnotations := map[string]string{storageVolumeAnnotationKey: volume.Name}
	for k, v := range pv.Annotations {
		newAnnotations[k] = v
	}

	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        volume.Name,
			Namespace:   aeroCluster.Namespace,
			Annotations: newAnnotations,
			Labels:      pv.Labels,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeMode:  &pv.VolumeMode,
			AccessModes: accessModes,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: pv.Size,
				},
			},
			StorageClassName: &pv.StorageClass,
			Selector:         pv.Selector,
		},
	}
}

func createVolumeForVolumeAttachment(volume *asdbv1.VolumeSpec) corev1.Volume {
	return corev1.Volume{
		Name: volume.Name,
		// Add all type of source,
		// we have already validated in webhook that only one of the source is present, rest are nil.
		VolumeSource: corev1.VolumeSource{
			ConfigMap: volume.Source.ConfigMap,
			Secret:    volume.Source.Secret,
			EmptyDir:  volume.Source.EmptyDir,
			HostPath:  volume.Source.HostPath,
		},
	}
}

// Add dummy volumeAttachment for aerospike, init container
func getFinalVolumeAttachmentsForVolume(volume *asdbv1.VolumeSpec, workDirPath string) (
	initContainerAttachments,
	containerAttachments []asdbv1.VolumeAttachment,
) {
	// Create dummy attachment for initContainer
	initVolumePath := "/" + volume.Name // Using volume name for initContainer

	// User-specified init container attachments are always honoured.
	initContainerAttachments = append(
		initContainerAttachments, volume.InitContainers...,
	)

	aerosikeInitContainerAttachment := asdbv1.VolumeAttachment{
		ContainerName: asdbv1.AerospikeInitContainerName,
		Path:          initVolumePath,
	}

	// Create dummy attachment for aerospike server container
	containerAttachments = append(containerAttachments, volume.Sidecars...)

	if volume.Aerospike != nil {
		// Special handling for workdir mount in aerospike server container for FIPS compliance.
		// workdir has sub directories (smd, usr) that need to be mounted separately.
		if volume.Aerospike.Path == workDirPath {
			containerAttachments = append(containerAttachments,
				getWorkDirSubPathVolumeMounts(volume.Aerospike.Path)...)
		} else {
			containerAttachment := asdbv1.VolumeAttachment{
				ContainerName: asdbv1.AerospikeServerContainerName,
				Path:          volume.Aerospike.Path,
			}

			// Mount options (ReadOnly, SubPath, SubPathExpr, MountPropagation...) are only
			// applicable and enforced for hostPath volumes in aerospike containers.
			if volume.Source.HostPath != nil {
				containerAttachment.AttachmentOptions = asdbv1.AttachmentOptions{
					MountOptions: volume.Aerospike.MountOptions,
				}

				aerosikeInitContainerAttachment.AttachmentOptions = asdbv1.AttachmentOptions{
					MountOptions: volume.Aerospike.MountOptions,
				}
			}

			containerAttachments = append(containerAttachments, containerAttachment)
		}
	}

	// Auto-mount in the init container only for volumes it actually needs to access:
	// - PersistentVolumes: the init container must wipe/initialize them before ASD starts.
	// - Volumes with an Aerospike attachment: the init container sets up the workdir (smd,
	//   usr/udf/lua) under them.
	// Non-PV volumes that are not used by Aerospike (e.g. ConfigMap/Secret sidecars) have
	// no role in the init container and are skipped; they remain accessible via the explicit
	// volume.InitContainers field if a user ever needs them there.
	if volume.Source.PersistentVolume != nil || volume.Aerospike != nil {
		initContainerAttachments = append(
			initContainerAttachments, aerosikeInitContainerAttachment,
		)
	}

	return initContainerAttachments, containerAttachments
}

func addVolumeMountInContainer(
	volumeName string, volumeAttachments []asdbv1.VolumeAttachment,
	containers []corev1.Container, pathPrefix string,
) {
	var (
		mountPath   string
		volumeMount corev1.VolumeMount
	)

	for _, volumeAttachment := range volumeAttachments {
		for idx := range containers {
			container := &containers[idx]

			if container.Name != volumeAttachment.ContainerName {
				continue
			}

			if container.Name == asdbv1.AerospikeInitContainerName {
				mountPath = pathPrefix + volumeAttachment.Path
			} else {
				mountPath = volumeAttachment.Path
			}

			volumeMount = corev1.VolumeMount{
				Name:             volumeName,
				MountPath:        mountPath,
				ReadOnly:         asdbv1.GetBool(volumeAttachment.ReadOnly),
				SubPath:          volumeAttachment.SubPath,
				SubPathExpr:      volumeAttachment.SubPathExpr,
				MountPropagation: volumeAttachment.MountPropagation,
			}

			container.VolumeMounts = append(
				container.VolumeMounts, volumeMount,
			)

			break
		}
	}
}

func addVolumeDeviceInContainer(
	volumeName string, volumeAttachments []asdbv1.VolumeAttachment,
	containers []corev1.Container, pathPrefix string,
) {
	var volumeDevice corev1.VolumeDevice

	for _, volumeAttachment := range volumeAttachments {
		for idx := range containers {
			container := &containers[idx]

			if container.Name == volumeAttachment.ContainerName {
				if container.Name == asdbv1.AerospikeInitContainerName {
					volumeDevice = corev1.VolumeDevice{
						Name:       volumeName,
						DevicePath: pathPrefix + volumeAttachment.Path,
					}
				} else {
					volumeDevice = corev1.VolumeDevice{
						Name:       volumeName,
						DevicePath: volumeAttachment.Path,
					}
				}

				container.VolumeDevices = append(
					container.VolumeDevices, volumeDevice,
				)

				break
			}
		}
	}
}

func getSTSContainerPort(
	multiPodPerHost *bool, aeroConf *asdbv1.AerospikeConfigSpec, aeroNetworkPolicy *asdbv1.AerospikeNetworkPolicy,
) []corev1.ContainerPort {
	ports := make([]corev1.ContainerPort, 0, len(defaultContainerPorts))
	portNames := make([]string, 0, len(defaultContainerPorts))
	podOnlyNetwork := true

	// Check for podOnlyNetwork for all TLS and nonTLS fields.
	if svcPort := asdbv1.GetServicePort(aeroConf); svcPort != nil {
		podOnlyNetwork = aeroNetworkPolicy.AccessType == asdbv1.AerospikeNetworkTypePod &&
			aeroNetworkPolicy.AlternateAccessType == asdbv1.AerospikeNetworkTypePod
	}

	if _, tlsSvcPort := asdbv1.GetServiceTLSNameAndPort(aeroConf); tlsSvcPort != nil {
		podOnlyNetwork = podOnlyNetwork && aeroNetworkPolicy.TLSAccessType == asdbv1.AerospikeNetworkTypePod &&
			aeroNetworkPolicy.TLSAlternateAccessType == asdbv1.AerospikeNetworkTypePod
	}

	// Sorting defaultContainerPorts to fetch map in an ordered manner.
	// Helps reduce unnecessary sts object updates.
	for portName := range defaultContainerPorts {
		portNames = append(portNames, portName)
	}

	sort.Strings(portNames)

	for _, portName := range portNames {
		portInfo := defaultContainerPorts[portName]
		configPort := asdbv1.GetPortFromConfig(
			aeroConf, portInfo.connectionType, portInfo.configParam,
		)

		if configPort == nil {
			continue
		}

		containerPort := corev1.ContainerPort{
			Name:          portName,
			ContainerPort: *configPort,
			Protocol:      corev1.ProtocolTCP,
		}
		// Single pod per host. Enable hostPort setting
		// when pod only network is not defined.
		// The hostPort setting applies to the Kubernetes containers.
		// The container port will be exposed to the external network at <hostIP>:<hostPort>,
		// where the hostIP is the IP address of the Kubernetes node where
		// the container is running and the hostPort is the port requested by the user.
		// networkLoadBalancer uses the per-pod NodePort Service instead, so hostPort stays unset.
		if !asdbv1.GetBool(multiPodPerHost) && portInfo.exposedOnHost && !podOnlyNetwork &&
			!aeroNetworkPolicy.UsesNetworkLoadBalancer() {
			containerPort.HostPort = containerPort.ContainerPort
		}

		ports = append(ports, containerPort)
	}

	return ports
}

func getSTSPodOrdinal(podName string) (*int32, error) {
	parts := strings.Split(podName, "-")
	ordinalStr := parts[len(parts)-1]

	ordinal, err := strconv.ParseInt(ordinalStr, 10, 32)
	if err != nil {
		return nil, err
	}

	result := int32(ordinal)

	return &result, nil
}

func getSTSPodName(statefulSetName string, index int32) string {
	return fmt.Sprintf("%s-%d", statefulSetName, index)
}

// podEnv returns the env vars the operator sets on both the aerospike-init and aerospike-server containers.
func (r *SingleClusterReconciler) podEnv() []corev1.EnvVar {
	tlsName, _ := asdbv1.GetServiceTLSNameAndPort(r.aeroCluster.Spec.AerospikeConfig)

	return []corev1.EnvVar{
		newSTSEnvVar("MY_POD_NAME", "metadata.name"),
		newSTSEnvVar("MY_POD_NAMESPACE", "metadata.namespace"),
		newSTSEnvVar("MY_POD_IP", "status.podIP"),
		// Every pod IP, comma separated, primary family first. Kubelet sets it when the container
		// starts, so akoinit has both families even before the pod status is published.
		newSTSEnvVar("MY_POD_IPS", "status.podIPs"),
		newSTSEnvVar("MY_HOST_IP", "status.hostIP"),
		newSTSEnvVarStatic("MY_POD_TLS_NAME", tlsName),
		newSTSEnvVarStatic("MY_POD_CLUSTER_NAME", r.aeroCluster.Name),
	}
}

// initContainerEnv returns the env vars the operator sets on the aerospike-init container.
func (r *SingleClusterReconciler) initContainerEnv(stsName string) []corev1.EnvVar {
	return append(
		r.podEnv(),
		// Headless service has the same name as AerospikeCluster
		newSTSEnvVarStatic("SERVICE", getSTSHeadLessSvcName(r.aeroCluster)),
		// TODO: Do we need this var?
		newSTSEnvVarStatic("CONFIG_MAP_NAME", stsName),
	)
}

func newSTSEnvVar(name, fieldPath string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: fieldPath,
			},
		},
	}
}

func newSTSEnvVarStatic(name, value string) corev1.EnvVar {
	return corev1.EnvVar{
		Name:  name,
		Value: value,
	}
}

// Return if volume with name given is present in volumes array else return nil.
func getVolume(
	volumes []corev1.Volume, name string,
) *corev1.Volume {
	for idx := range volumes {
		if volumes[idx].Name == name {
			return &volumes[idx]
		}
	}

	return nil
}

// Merge and return two core volume arrays with unique entry.
func (r *SingleClusterReconciler) appendUniqueVolume(
	stSpecVolumes []corev1.Volume, externalSpecVolumes []corev1.Volume,
) []corev1.Volume {
	for idx := range externalSpecVolumes {
		if getVolume(stSpecVolumes, externalSpecVolumes[idx].Name) == nil {
			stSpecVolumes = append(stSpecVolumes, externalSpecVolumes[idx])
		}
	}

	return stSpecVolumes
}
