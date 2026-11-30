package cluster

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/common"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
)

func getSTSHeadLessSvcName(aeroCluster *asdbv1.AerospikeCluster) string {
	return aeroCluster.Name
}

func (r *SingleClusterReconciler) createOrUpdateSTSHeadlessSvc(ctx context.Context) error {
	specHeadlessSvc := &r.aeroCluster.Spec.HeadlessService
	serviceName := getSTSHeadLessSvcName(r.aeroCluster)
	service := &corev1.Service{}

	defaultMetadata := asdbv1.AerospikeObjectMeta{
		Labels: utils.LabelsForAerospikeCluster(r.aeroCluster.Name),
	}

	err := r.Get(
		ctx, types.NamespacedName{
			Name: serviceName, Namespace: r.aeroCluster.Namespace,
		}, service,
	)
	if err != nil {
		if !errors.IsNotFound(err) {
			return err
		}

		r.Log.Info("Creating headless Service for cluster",
			"service", utils.NewNamespacedName(r.aeroCluster.Namespace, serviceName))

		if specHeadlessSvc.Metadata.Annotations != nil {
			if defaultMetadata.Annotations == nil {
				defaultMetadata.Annotations = make(map[string]string)
			}

			maps.Copy(defaultMetadata.Annotations, specHeadlessSvc.Metadata.Annotations)
		}

		if specHeadlessSvc.Metadata.Labels != nil {
			maps.Copy(defaultMetadata.Labels, specHeadlessSvc.Metadata.Labels)
		}

		service = &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        serviceName,
				Namespace:   r.aeroCluster.Namespace,
				Annotations: defaultMetadata.Annotations,
				Labels:      defaultMetadata.Labels,
			},
			Spec: corev1.ServiceSpec{
				PublishNotReadyAddresses: true,
				ClusterIP:                corev1.ClusterIPNone,
				Selector:                 utils.LabelsForAerospikeCluster(r.aeroCluster.Name),
			},
		}

		if asdbv1.IsAdvertiseIPv6Enabled(r.aeroCluster) {
			service.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicyPreferDualStack)
		}

		service.Spec.Ports = r.getServicePorts()

		// Set AerospikeCluster instance as the owner and controller
		err = controllerutil.SetControllerReference(
			r.aeroCluster, service, r.Scheme,
		)
		if err != nil {
			return err
		}

		if err = r.Create(
			ctx, service, common.CreateOption,
		); err != nil {
			return fmt.Errorf(
				"create headless Service %s for cluster: %w",
				utils.NamespacedName(service.Namespace, service.Name), err,
			)
		}

		r.Log.Info("Created new headless Service",
			"service", utils.GetNamespacedName(service))

		return nil
	}

	r.Log.Info("Headless Service already exists, checking for update",
		"service", utils.GetNamespacedName(service))

	return r.updateService(
		ctx,
		service,
		r.aeroCluster.Status.HeadlessService.Metadata,
		specHeadlessSvc.Metadata,
		defaultMetadata,
	)
}

func (r *SingleClusterReconciler) reconcileSTSLoadBalancerSvc(ctx context.Context) error {
	loadBalancer := r.aeroCluster.Spec.SeedsFinderServices.LoadBalancer
	serviceName := r.aeroCluster.Name + "-lb"

	if loadBalancer == nil {
		return r.deleteLBServiceIfPresent(ctx, serviceName, r.aeroCluster.Namespace)
	}

	service := &corev1.Service{}
	servicePort := r.getLBServicePort(loadBalancer)

	if err := r.Get(
		ctx, types.NamespacedName{
			Name: serviceName, Namespace: r.aeroCluster.Namespace,
		}, service,
	); err != nil {
		if errors.IsNotFound(err) {
			r.Log.Info("Creating LoadBalancer Service for cluster",
				"service", utils.NewNamespacedName(r.aeroCluster.Namespace, serviceName))
			ls := utils.LabelsForAerospikeCluster(r.aeroCluster.Name)

			service = &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:        serviceName,
					Namespace:   r.aeroCluster.Namespace,
					Annotations: loadBalancer.Annotations,
					Labels:      ls,
				},
				Spec: corev1.ServiceSpec{
					Type:     corev1.ServiceTypeLoadBalancer,
					Selector: ls,
					Ports: []corev1.ServicePort{
						servicePort,
					},
				},
			}

			if len(loadBalancer.LoadBalancerSourceRanges) > 0 {
				service.Spec.LoadBalancerSourceRanges = loadBalancer.LoadBalancerSourceRanges
			}

			if len(loadBalancer.ExternalTrafficPolicy) > 0 {
				service.Spec.ExternalTrafficPolicy = loadBalancer.ExternalTrafficPolicy
			}

			if loadBalancer.IPFamilyPolicy != "" {
				service.Spec.IPFamilyPolicy = new(loadBalancer.IPFamilyPolicy)
			}

			// Set AerospikeCluster instance as the owner and controller
			if nErr := controllerutil.SetControllerReference(
				r.aeroCluster, service, r.Scheme,
			); nErr != nil {
				return nErr
			}

			if nErr := r.Create(
				ctx, service, common.CreateOption,
			); nErr != nil {
				return nErr
			}

			r.Log.Info("Created new LoadBalancer Service",
				"service", utils.GetNamespacedName(service))

			return nil
		}

		return err
	}

	r.Log.Info("LoadBalancer Service already exists for cluster, checking for update",
		"service", utils.GetNamespacedName(service))

	if !utils.IsOwnedBy(service, r.aeroCluster) {
		return fmt.Errorf(
			"existing LoadBalancer Service %s: not created/owned by operator",
			utils.NamespacedName(service.Namespace, service.Name),
		)
	}

	return r.updateLBService(ctx, service, &servicePort, loadBalancer)
}

func (r *SingleClusterReconciler) deleteLBServiceIfPresent(ctx context.Context, svcName, svcNamespace string) error {
	service := &corev1.Service{}
	service.Name = svcName
	service.Namespace = svcNamespace

	// Get the LB service
	if err := r.Get(
		ctx, types.NamespacedName{
			Name: svcName, Namespace: svcNamespace,
		}, service,
	); err != nil {
		if errors.IsNotFound(err) {
			// LB service is already deleted
			return nil
		}

		return err
	}

	if !utils.IsOwnedBy(service, r.aeroCluster) {
		r.Log.Info(
			"LoadBalancer Service is not created/owned by operator. Skipping delete",
			"service", utils.GetNamespacedName(service),
		)

		return nil
	}

	// Delete the LB service
	return r.Delete(ctx, service)
}

func (r *SingleClusterReconciler) updateLBService(ctx context.Context, service *corev1.Service,
	servicePort *corev1.ServicePort,
	loadBalancer *asdbv1.LoadBalancerSpec) error {
	updateLBService := false

	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != servicePort.Port ||
		service.Spec.Ports[0].TargetPort != servicePort.TargetPort ||
		service.Spec.Ports[0].Name != servicePort.Name {
		updateLBService = true
		service.Spec.Ports = []corev1.ServicePort{
			*servicePort,
		}
	}

	if !reflect.DeepEqual(service.Annotations, loadBalancer.Annotations) {
		service.Annotations = loadBalancer.Annotations
		updateLBService = true
	}

	if !reflect.DeepEqual(service.Spec.LoadBalancerSourceRanges, loadBalancer.LoadBalancerSourceRanges) {
		service.Spec.LoadBalancerSourceRanges = loadBalancer.LoadBalancerSourceRanges
		updateLBService = true
	}

	if !reflect.DeepEqual(service.Spec.ExternalTrafficPolicy, loadBalancer.ExternalTrafficPolicy) {
		service.Spec.ExternalTrafficPolicy = loadBalancer.ExternalTrafficPolicy
		updateLBService = true
	}

	if isIPFamilyPolicyUpdated(service, cmp.Or(loadBalancer.IPFamilyPolicy, corev1.IPFamilyPolicySingleStack)) {
		updateLBService = true
	}

	if updateLBService {
		if err := r.Update(
			ctx, service, common.UpdateOption,
		); err != nil {
			return fmt.Errorf(
				"update LoadBalancer Service %s: %w",
				utils.NamespacedName(service.Namespace, service.Name), err,
			)
		}
	} else {
		r.Log.Info("LoadBalancer Service update not required, skipping",
			"service", utils.GetNamespacedName(service))

		return nil
	}

	r.Log.Info("LoadBalancer Service updated",
		"service", utils.GetNamespacedName(service))

	return nil
}

func (r *SingleClusterReconciler) reconcilePodService(ctx context.Context, rackState *RackState) error {
	// A per-pod NodePort Service is created when multiPodPerHost is true, and also when
	// networkLoadBalancer is set.
	// Status still has the previous policy during this reconcile, so leaving
	// networkLoadBalancer deletes those Services on this pass when multiPodPerHost is false.
	if !isPodServiceManaged(
		asdbv1.GetBool(r.aeroCluster.Spec.PodSpec.MultiPodPerHost),
		r.aeroCluster.Spec.AerospikeNetworkPolicy.UsesNetworkLoadBalancer(),
		r.aeroCluster.Status.AerospikeNetworkPolicy.UsesNetworkLoadBalancer(),
	) {
		return nil
	}

	// Safe check to delete all dangling pod services which are no longer required
	if !podServiceNeeded(r.aeroCluster.Spec.PodSpec.MultiPodPerHost, &r.aeroCluster.Spec.AerospikeNetworkPolicy) {
		return r.cleanupDanglingPodServices(ctx, rackState)
	}

	return r.createOrUpdatePodServiceIfNeeded(ctx, r.getRackPodNames(rackState))
}

func (r *SingleClusterReconciler) createOrUpdatePodService(ctx context.Context, pName, pNamespace string) error {
	podService := &r.aeroCluster.Spec.PodService
	service := &corev1.Service{}

	err := r.Get(
		ctx, types.NamespacedName{
			Name: pName, Namespace: pNamespace,
		}, service,
	)
	if err != nil {
		if !errors.IsNotFound(err) {
			return err
		}

		r.Log.Info("Creating new Service for Pod",
			"service", utils.NewNamespacedName(pNamespace, pName),
			"pod", utils.NewNamespacedName(pNamespace, pName))
		// NodePort will be allocated automatically
		service = &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:        pName,
				Namespace:   pNamespace,
				Annotations: podService.Metadata.Annotations,
				Labels:      podService.Metadata.Labels,
			},
			Spec: corev1.ServiceSpec{
				PublishNotReadyAddresses: true,
				Type:                     corev1.ServiceTypeNodePort,
				Selector: map[string]string{
					"statefulset.kubernetes.io/pod-name": pName,
				},
				ExternalTrafficPolicy: "Local",
			},
		}

		if asdbv1.IsAdvertiseIPv6Enabled(r.aeroCluster) {
			service.Spec.IPFamilyPolicy = ptr.To(corev1.IPFamilyPolicyPreferDualStack)
		}

		service.Spec.Ports = r.getServicePorts()

		// Set AerospikeCluster instance as the owner and controller.
		// It is created before Pod, so Pod cannot be the owner
		err := controllerutil.SetControllerReference(
			r.aeroCluster, service, r.Scheme,
		)
		if err != nil {
			return err
		}

		if err := r.Create(
			ctx, service, common.CreateOption,
		); err != nil {
			return fmt.Errorf(
				"create Service for Pod %s: %w", utils.NamespacedName(pNamespace, pName), err,
			)
		}

		r.Log.Info("Created new Service for Pod",
			"service", utils.GetNamespacedName(service),
			"pod", utils.NewNamespacedName(pNamespace, pName))

		return nil
	}

	r.Log.Info("Service already exists, checking for update",
		"service", utils.GetNamespacedName(service))

	return r.updateService(
		ctx,
		service,
		r.aeroCluster.Status.PodService.Metadata,
		podService.Metadata,
		asdbv1.AerospikeObjectMeta{},
	)
}

func (r *SingleClusterReconciler) deletePodService(ctx context.Context, pName, pNamespace string) error {
	service := &corev1.Service{}
	service.Name = pName
	service.Namespace = pNamespace
	serviceName := types.NamespacedName{Name: pName, Namespace: pNamespace}

	if err := r.Delete(ctx, service); err != nil {
		if errors.IsNotFound(err) {
			r.Log.Info(
				"Pod Service not found for deletion, Skipping delete",
				"service", utils.NewNamespacedName(serviceName.Namespace, serviceName.Name),
				"pod", utils.NewNamespacedName(pNamespace, pName),
			)

			return nil
		}

		return fmt.Errorf("delete Service for Pod %s: %w", serviceName, err)
	}

	return nil
}

func (r *SingleClusterReconciler) areServicePortsUpdated(service *corev1.Service) bool {
	servicePorts := r.getServicePorts()

	servicePortsMap := make(map[string]int32)
	for _, port := range servicePorts {
		servicePortsMap[port.Name] = port.Port
	}

	specPortsMap := make(map[string]int32)
	for _, port := range service.Spec.Ports {
		specPortsMap[port.Name] = port.Port
	}

	if reflect.DeepEqual(servicePortsMap, specPortsMap) {
		return false
	}

	service.Spec.Ports = servicePorts

	return true
}

func (r *SingleClusterReconciler) getServicePorts() []corev1.ServicePort {
	servicePorts := make([]corev1.ServicePort, 0)

	if svcPort := asdbv1.GetServicePort(
		r.aeroCluster.Spec.
			AerospikeConfig,
	); svcPort != nil {
		servicePorts = append(
			servicePorts, corev1.ServicePort{
				Name: asdbv1.ServicePortName,
				Port: *svcPort,
			},
		)
	}

	if _, tlsPort := asdbv1.GetServiceTLSNameAndPort(
		r.aeroCluster.Spec.AerospikeConfig,
	); tlsPort != nil {
		servicePorts = append(
			servicePorts, corev1.ServicePort{
				Name: asdbv1.ServiceTLSPortName,
				Port: *tlsPort,
			},
		)
	}

	if adminPort := asdbv1.GetAdminPort(
		r.aeroCluster.Spec.
			AerospikeConfig,
	); adminPort != nil {
		servicePorts = append(
			servicePorts, corev1.ServicePort{
				Name: asdbv1.AdminPortName,
				Port: *adminPort,
			},
		)
	}

	if _, adminTLSPort := asdbv1.GetAdminTLSNameAndPort(
		r.aeroCluster.Spec.AerospikeConfig,
	); adminTLSPort != nil {
		servicePorts = append(
			servicePorts, corev1.ServicePort{
				Name: asdbv1.AdminTLSPortName,
				Port: *adminTLSPort,
			},
		)
	}

	return servicePorts
}

func (r *SingleClusterReconciler) getLBServicePort(loadBalancer *asdbv1.LoadBalancerSpec) corev1.ServicePort {
	var targetPort int32
	if loadBalancer.TargetPort >= 1024 {
		// if target port is specified in CR.
		targetPort = loadBalancer.TargetPort
	} else if tlsName, tlsPort := asdbv1.GetServiceTLSNameAndPort(
		r.aeroCluster.Spec.AerospikeConfig,
	); tlsName != "" && tlsPort != nil {
		targetPort = *tlsPort
	} else {
		targetPort = *asdbv1.GetServicePort(r.aeroCluster.Spec.AerospikeConfig)
	}

	var port int32
	if loadBalancer.Port >= 1024 {
		// If port is specified in CR.
		port = loadBalancer.Port
	} else {
		port = targetPort
	}

	return corev1.ServicePort{
		Port:       port,
		Name:       loadBalancer.PortName,
		TargetPort: intstr.FromInt(int(targetPort)),
	}
}

func (r *SingleClusterReconciler) cleanupDanglingPodServices(ctx context.Context, rackState *RackState) error {
	podList, err := r.getRackPodList(ctx, rackState.Rack.ID, rackState.Rack.Revision)
	if err != nil {
		return err
	}

	for idx := range podList.Items {
		if err := r.deletePodService(ctx, podList.Items[idx].Name, podList.Items[idx].Namespace); err != nil {
			return err
		}
	}

	return nil
}

// isPodServiceManaged reports whether per-pod Services should be reconciled.
// statusNLB is the previous policy, so leaving networkLoadBalancer still cleans them up once.
func isPodServiceManaged(multiPodPerHost, specNLB, statusNLB bool) bool {
	return multiPodPerHost || specNLB || statusNLB
}

func podServiceNeeded(multiPodPerHost *bool, networkPolicy *asdbv1.AerospikeNetworkPolicy) bool {
	// networkLoadBalancer needs a per-pod NodePort even when multiPodPerHost is false.
	if networkPolicy == nil || (!asdbv1.GetBool(multiPodPerHost) && !networkPolicy.UsesNetworkLoadBalancer()) {
		return false
	}

	networkSet := sets.NewString(
		string(asdbv1.AerospikeNetworkTypePod),
		string(asdbv1.AerospikeNetworkTypeCustomInterface),
		string(networkPolicy.AccessType),
		string(networkPolicy.TLSAccessType),
		string(networkPolicy.AlternateAccessType),
		string(networkPolicy.TLSAlternateAccessType),
	)

	// If len of set is more than 2, it means the network type different from "pod" and "customInterface" are present.
	// In that case, pod service is required
	return networkSet.Len() > 2
}

func (r *SingleClusterReconciler) createOrUpdatePodServiceIfNeeded(ctx context.Context, pods []string) error {
	if !podServiceNeeded(r.aeroCluster.Spec.PodSpec.MultiPodPerHost, &r.aeroCluster.Spec.AerospikeNetworkPolicy) {
		return nil
	}
	// Create services for all pods if the network policy is changed and rely on nodePort service
	for idx := range pods {
		if err := r.createOrUpdatePodService(
			ctx, pods[idx], r.aeroCluster.Namespace,
		); err != nil {
			return err
		}
	}

	return nil
}

func (r *SingleClusterReconciler) getServiceTLSNameAndPortIfConfigured() (tlsName string, port *int32) {
	tlsName, port = asdbv1.GetServiceTLSNameAndPort(r.aeroCluster.Spec.AerospikeConfig)
	if tlsName != "" && r.aeroCluster.Status.AerospikeConfig != nil {
		statusTLSName, _ := asdbv1.GetServiceTLSNameAndPort(r.aeroCluster.Status.AerospikeConfig)
		statusPort := asdbv1.GetServicePort(r.aeroCluster.Status.AerospikeConfig)

		if statusTLSName == "" && statusPort != nil {
			tlsName = ""
		}
	}

	return tlsName, port
}

func (r *SingleClusterReconciler) isServiceMetadataUpdated(
	service *corev1.Service,
	statusMetadata,
	specMetadata,
	defaultMetadata asdbv1.AerospikeObjectMeta,

) bool {
	var needsUpdate bool

	if !reflect.DeepEqual(statusMetadata.Annotations, specMetadata.Annotations) {
		annotations := make(map[string]string)

		maps.Copy(annotations, defaultMetadata.Annotations)
		maps.Copy(annotations, specMetadata.Annotations)
		service.Annotations = annotations
		needsUpdate = true
	}

	if !reflect.DeepEqual(statusMetadata.Labels, specMetadata.Labels) {
		labels := make(map[string]string)

		maps.Copy(labels, defaultMetadata.Labels)
		maps.Copy(labels, specMetadata.Labels)
		service.Labels = labels
		needsUpdate = true
	}

	return needsUpdate
}

// ipFamilyPolicy returns the ipFamilyPolicy of the headless and per-pod Services: PreferDualStack while
// advertise-ipv6 is set, as kube-proxy and DNS cover only a Service's own families, and SingleStack otherwise.
func (r *SingleClusterReconciler) ipFamilyPolicy() corev1.IPFamilyPolicy {
	if asdbv1.IsAdvertiseIPv6Enabled(r.aeroCluster) {
		return corev1.IPFamilyPolicyPreferDualStack
	}

	return corev1.IPFamilyPolicySingleStack
}

// isIPFamilyPolicyUpdated returns true if the Service's ipFamilyPolicy had to be changed.
func isIPFamilyPolicyUpdated(service *corev1.Service, want corev1.IPFamilyPolicy) bool {
	// An unset policy is defaulted to SingleStack by the API server.
	if ptr.Deref(service.Spec.IPFamilyPolicy, corev1.IPFamilyPolicySingleStack) == want {
		return false
	}

	service.Spec.IPFamilyPolicy = new(want)

	return true
}

func (r *SingleClusterReconciler) updateService(
	ctx context.Context,
	service *corev1.Service,
	statusMetadata,
	specMetadata,
	defaultMetadata asdbv1.AerospikeObjectMeta,
) error {
	var needsUpdate bool

	if r.isServiceMetadataUpdated(service, statusMetadata, specMetadata, defaultMetadata) {
		needsUpdate = true
	}

	if r.areServicePortsUpdated(service) {
		needsUpdate = true
	}

	// Ensure PublishNotReadyAddresses is set. This field is always required for
	// both the headless and per-pod NodePort services so that pods are reachable
	// before they become Ready (e.g. during rolling restarts). It may be absent
	// on services created by older AKO versions and must be backfilled on upgrade.
	if !service.Spec.PublishNotReadyAddresses {
		service.Spec.PublishNotReadyAddresses = true
		needsUpdate = true
	}

	if isIPFamilyPolicyUpdated(service, r.ipFamilyPolicy()) {
		needsUpdate = true
	}

	if needsUpdate {
		if err := r.Update(
			ctx, service, common.UpdateOption,
		); err != nil {
			return fmt.Errorf(
				"update Service %s: %w",
				utils.NamespacedName(service.Namespace, service.Name), err,
			)
		}

		r.Log.Info("Service updated",
			"service", utils.GetNamespacedName(service))

		return nil
	}

	r.Log.Info("Service update not required, skipping update",
		"service", utils.GetNamespacedName(service))

	return nil
}
