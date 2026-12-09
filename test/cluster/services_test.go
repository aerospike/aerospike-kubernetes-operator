package cluster

import (
	"cmp"
	goctx "context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	lib "github.com/aerospike/aerospike-management-lib"
)

var (
	loadBalancersPerCloud = map[CloudProvider]asdbv1.LoadBalancerSpec{
		CloudProviderGCP: {
			Annotations: map[string]string{
				"cloud.google.com/load-balancer-type": "Internal",
			},
		},
		CloudProviderAWS: {
			Annotations: map[string]string{
				"service.beta.kubernetes.io/aws-load-balancer-type":                              "nlb",
				"service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled": "true",
				"service.beta.kubernetes.io/aws-load-balancer-internal":                          "true",
				"service.beta.kubernetes.io/aws-load-balancer-backend-protocol":                  "(ssl|tcp)",
			},
			LoadBalancerSourceRanges: []string{"10.0.0.0/8"},
		},
	}
)

var _ = Describe(
	"ClusterService", func() {
		ctx := goctx.TODO()
		aeroCluster := &asdbv1.AerospikeCluster{}

		AfterEach(
			func() {
				Expect(DeleteCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())
				Expect(CleanupPVC(k8sClient, aeroCluster.Namespace, aeroCluster.Name)).ToNot(HaveOccurred())
			},
		)
		It(
			"Validate create LB", func() {
				By("DeployCluster with LB")

				clusterNamespacedName := test.GetNamespacedName(
					"load-balancer-create", namespace,
				)
				aeroCluster = createDummyAerospikeCluster(
					clusterNamespacedName, 2,
				)
				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = createLoadBalancer()
				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validate LB service exists")
				validateLoadBalancerExists(aeroCluster)
			},
		)

		It(
			"Validate update LB", func() {
				By("DeployCluster")

				clusterNamespacedName := test.GetNamespacedName(
					"load-balancer-invalid", namespace,
				)
				aeroCluster = createDummyAerospikeCluster(
					clusterNamespacedName, 2,
				)
				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = createLoadBalancer()
				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("UpdateCluster with LB")

				aeroCluster.Spec.SeedsFinderServices.LoadBalancer.ExternalTrafficPolicy = "Cluster"
				Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())
			},
		)

		It(
			"Validate create LB in an existing cluster", func() {
				By("DeployCluster without LB")

				clusterNamespacedName := test.GetNamespacedName(
					"load-balancer-update", namespace,
				)
				aeroCluster = createDummyAerospikeCluster(
					clusterNamespacedName, 2,
				)
				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = nil
				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				service := &corev1.Service{}
				err := k8sClient.Get(
					goctx.TODO(), loadBalancerName(aeroCluster), service,
				)
				Expect(err).To(HaveOccurred())

				By("UpdateCluster with LB")

				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = createLoadBalancer()
				err = updateCluster(k8sClient, ctx, aeroCluster)
				Expect(err).ToNot(HaveOccurred())

				By("Validate LB service exists")
				validateLoadBalancerExists(aeroCluster)
			},
		)

		It(
			"Validate delete LB", func() {
				By("DeployCluster with LB")

				clusterNamespacedName := test.GetNamespacedName(
					"load-balancer-delete", namespace,
				)
				aeroCluster = createDummyAerospikeCluster(
					clusterNamespacedName, 2,
				)
				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = createLoadBalancer()
				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validate LB service exists")
				validateLoadBalancerExists(aeroCluster)

				By("Delete LB from the CR")

				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = nil
				err := updateCluster(k8sClient, ctx, aeroCluster)
				Expect(err).ToNot(HaveOccurred())

				By("Validate LB service is deleted")
				validateLoadBalancerSvcDeleted(aeroCluster)
			},
		)

		It(
			"Validate LB ipFamilyPolicy update", func() {
				By("DeployCluster with LB")

				clusterNamespacedName := test.GetNamespacedName("load-balancer-ip-family", namespace)
				aeroCluster = createDummyAerospikeCluster(clusterNamespacedName, 2)
				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = createLoadBalancer()
				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				validateLoadBalancerIPFamilyPolicy(ctx, aeroCluster, "")

				// The policy is switched in place, so the LB must keep its IPv4 address.
				lbAddress := loadBalancerIPv4Address(ctx, aeroCluster)

				By("Set PreferDualStack")

				aeroCluster.Spec.SeedsFinderServices.LoadBalancer.IPFamilyPolicy = corev1.IPFamilyPolicyPreferDualStack
				Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				validateLoadBalancerIPFamilyPolicy(ctx, aeroCluster, corev1.IPFamilyPolicyPreferDualStack)
				Expect(loadBalancerIPv4Address(ctx, aeroCluster)).To(Equal(lbAddress))

				By("Unset ipFamilyPolicy")

				aeroCluster.Spec.SeedsFinderServices.LoadBalancer.IPFamilyPolicy = ""
				Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				validateLoadBalancerIPFamilyPolicy(ctx, aeroCluster, "")
				Expect(loadBalancerIPv4Address(ctx, aeroCluster)).To(Equal(lbAddress))
			},
		)

		It(
			"Validate LB service skip deletion when created from outside", func() {
				By("DeployCluster without LB")

				clusterNamespacedName := test.GetNamespacedName(
					"load-balancer-skip", namespace,
				)
				aeroCluster = createDummyAerospikeCluster(
					clusterNamespacedName, 2,
				)
				// Deploy cluster without LoadBalancer spec
				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = nil
				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Manually create external LB service (without owner reference)")

				externalLBService := getLBServiceObj(aeroCluster.Name, aeroCluster.Namespace)

				// Create service without owner reference (simulating external creation)
				Expect(k8sClient.Create(ctx, externalLBService)).ToNot(HaveOccurred())

				defer func() {
					Expect(k8sClient.Delete(ctx, externalLBService)).ToNot(HaveOccurred())
				}()

				validateLoadBalancerExists(aeroCluster)

				// trigger reconcile by updating spec to disable PDB (any spec change would do)
				aeroCluster.Spec.DisablePDB = ptr.To(false)
				Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				validateLoadBalancerExists(aeroCluster)
			},
		)

		It(
			"Validate create LB service failure when LB service already created from outside", func() {
				clusterNamespacedName := test.GetNamespacedName(
					"load-balancer-failure", namespace,
				)
				aeroCluster = createDummyAerospikeCluster(
					clusterNamespacedName, 2,
				)

				// LB service deletion takes time, ensure it's deleted before creating a new LB service
				validateLoadBalancerSvcDeleted(aeroCluster)

				By("DeployCluster without LB")

				By("Manually create external LB service (without owner reference)")

				externalLBService := getLBServiceObj(aeroCluster.Name, aeroCluster.Namespace)

				// Create service without owner reference (simulating external creation)
				Expect(k8sClient.Create(ctx, externalLBService)).ToNot(HaveOccurred())

				defer func() {
					_ = k8sClient.Delete(ctx, externalLBService)
				}()

				aeroCluster.Spec.SeedsFinderServices.LoadBalancer = createLoadBalancer()

				err := deployClusterWithTO(k8sClient, ctx, aeroCluster, retryInterval, shortRetry)
				Expect(err).To(HaveOccurred())

				By("Delete external LB service and retry cluster deployment")
				Expect(k8sClient.Delete(ctx, externalLBService)).ToNot(HaveOccurred())

				validateLoadBalancerSvcDeleted(aeroCluster)

				By("Wait for cluster to be created. It should pass as LB service is deleted")

				err = waitForAerospikeCluster(
					k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
					getTimeout(aeroCluster.Spec.Size), []asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterCompleted},
				)
				Expect(err).ToNot(HaveOccurred())

				validateLoadBalancerExists(aeroCluster)
			},
		)

		It(
			"Validate create headless service with default metadata", func() {
				By("Deploying cluster with headless service")

				clusterNamespacedName := test.GetNamespacedName("headless-service-create", namespace)
				aeroCluster = createDummyAerospikeCluster(clusterNamespacedName, 2)

				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validating headless service exists with correct metadata")

				svc := &corev1.Service{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      clusterNamespacedName.Name,
					Namespace: clusterNamespacedName.Namespace,
				}, svc)
				Expect(err).ToNot(HaveOccurred())
				Expect(svc.GetLabels()[asdbv1.AerospikeCustomResourceLabel]).To(Equal(clusterNamespacedName.Name))
				Expect(svc.GetLabels()[asdbv1.AerospikeAppLabel]).To(Equal(asdbv1.AerospikeAppLabelValue))
			})

		It(
			"Validate create and update headless service with correct metadata", func() {
				By("Deploying cluster with headless service")

				clusterNamespacedName := test.GetNamespacedName("headless-service-update", namespace)
				aeroCluster = createDummyAerospikeCluster(clusterNamespacedName, 2)

				aeroCluster.Spec.HeadlessService.Metadata.Annotations = map[string]string{
					"test-annotation": "test-annotation-value",
				}
				aeroCluster.Spec.HeadlessService.Metadata.Labels = map[string]string{
					"test-label": "test-label-value",
				}

				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validating headless service exists with correct metadata")

				svc := &corev1.Service{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      clusterNamespacedName.Name,
					Namespace: clusterNamespacedName.Namespace,
				}, svc)
				Expect(err).ToNot(HaveOccurred())
				Expect(svc.GetAnnotations()["test-annotation"]).To(Equal("test-annotation-value"))
				Expect(svc.GetLabels()["test-label"]).To(Equal("test-label-value"))
				Expect(svc.GetLabels()[asdbv1.AerospikeCustomResourceLabel]).To(Equal(clusterNamespacedName.Name))
				Expect(svc.GetLabels()[asdbv1.AerospikeAppLabel]).To(Equal(asdbv1.AerospikeAppLabelValue))

				By("Updating headless service metadata")

				aeroCluster.Spec.HeadlessService.Metadata.Annotations["new-annotation"] = "new-annotation-value"
				aeroCluster.Spec.HeadlessService.Metadata.Labels["new-label"] = "new-label-value"
				delete(aeroCluster.Spec.HeadlessService.Metadata.Annotations, "test-annotation")
				delete(aeroCluster.Spec.HeadlessService.Metadata.Labels, "test-label")

				Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validating headless service metadata was updated")

				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      clusterNamespacedName.Name,
					Namespace: clusterNamespacedName.Namespace,
				}, svc)
				Expect(err).ToNot(HaveOccurred())
				Expect(svc.GetAnnotations()).ToNot(HaveKey("test-annotation"))
				Expect(svc.GetLabels()).ToNot(HaveKey("test-label"))
				Expect(svc.GetAnnotations()["new-annotation"]).To(Equal("new-annotation-value"))
				Expect(svc.GetLabels()["new-label"]).To(Equal("new-label-value"))
				Expect(svc.GetLabels()[asdbv1.AerospikeCustomResourceLabel]).To(Equal(clusterNamespacedName.Name))
				Expect(svc.GetLabels()[asdbv1.AerospikeAppLabel]).To(Equal(asdbv1.AerospikeAppLabelValue))
			})

		It(
			"Validate create and update pod service with correct metadata", func() {
				By("Deploying cluster with pod service")

				clusterNamespacedName := test.GetNamespacedName("pod-service-test", namespace)
				aeroCluster = createDummyAerospikeCluster(clusterNamespacedName, 2)

				aeroCluster.Spec.PodService.Metadata.Annotations = map[string]string{
					"test-annotation": "test-annotation-value",
				}
				aeroCluster.Spec.PodService.Metadata.Labels = map[string]string{
					"test-label": "test-label-value",
				}

				Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validating pod service exists with correct metadata")

				for i := 0; i < 2; i++ {
					svc := &corev1.Service{}
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      fmt.Sprintf("%s-0-%d", clusterNamespacedName.Name, i),
						Namespace: clusterNamespacedName.Namespace,
					}, svc)
					Expect(err).ToNot(HaveOccurred())
					Expect(svc.GetAnnotations()["test-annotation"]).To(Equal("test-annotation-value"))
					Expect(svc.GetLabels()["test-label"]).To(Equal("test-label-value"))
				}

				By("Updating pod service metadata")

				aeroCluster.Spec.PodService.Metadata.Annotations["new-annotation"] = "new-annotation-value"
				aeroCluster.Spec.PodService.Metadata.Labels["new-label"] = "new-label-value"
				delete(aeroCluster.Spec.PodService.Metadata.Annotations, "test-annotation")
				delete(aeroCluster.Spec.PodService.Metadata.Labels, "test-label")

				Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

				By("Validating pod service metadata was updated")

				for i := 0; i < 2; i++ {
					svc := &corev1.Service{}
					err := k8sClient.Get(ctx, types.NamespacedName{
						Name:      fmt.Sprintf("%s-0-%d", clusterNamespacedName.Name, i),
						Namespace: clusterNamespacedName.Namespace,
					}, svc)
					Expect(err).ToNot(HaveOccurred())
					Expect(svc.GetAnnotations()).ToNot(HaveKey("test-annotation"))
					Expect(svc.GetLabels()).ToNot(HaveKey("test-label"))
					Expect(svc.GetAnnotations()["new-annotation"]).To(Equal("new-annotation-value"))
					Expect(svc.GetLabels()["new-label"]).To(Equal("new-label-value"))
				}
			})
	},
)

func createLoadBalancer() *asdbv1.LoadBalancerSpec {
	lb, validCloud := loadBalancersPerCloud[cloudProvider]
	Expect(validCloud).To(
		BeTrue(), fmt.Sprintf(
			"Can't find LoadBalancer specification for cloud provider \"%d\"",
			cloudProvider,
		),
	)

	return lib.DeepCopy(&lb).(*asdbv1.LoadBalancerSpec)
}

func loadBalancerName(aeroCluster *asdbv1.AerospikeCluster) types.NamespacedName {
	return types.NamespacedName{
		Name: aeroCluster.Name + "-lb", Namespace: aeroCluster.Namespace,
	}
}

func validateLoadBalancerExists(aeroCluster *asdbv1.AerospikeCluster) {
	service := &corev1.Service{}
	err := k8sClient.Get(goctx.TODO(), loadBalancerName(aeroCluster), service)
	Expect(err).ToNot(HaveOccurred())
	Expect(service.Spec.Type).To(BeEquivalentTo("LoadBalancer"))
}

// validateLoadBalancerIPFamilyPolicy checks the LB Service has the spec's ipFamilyPolicy, SingleStack when unset,
// and IPv6 only when a dual-stack policy is set on a dual-stack K8s cluster.
func validateLoadBalancerIPFamilyPolicy(
	ctx goctx.Context, aeroCluster *asdbv1.AerospikeCluster, policy corev1.IPFamilyPolicy,
) {
	dualStackCluster, err := isDualStackCluster(ctx)
	Expect(err).ToNot(HaveOccurred())

	wantPolicy := cmp.Or(policy, corev1.IPFamilyPolicySingleStack)
	wantFamilies := []corev1.IPFamily{corev1.IPv4Protocol}

	if wantPolicy != corev1.IPFamilyPolicySingleStack && dualStackCluster {
		wantFamilies = append(wantFamilies, corev1.IPv6Protocol)
	}

	service := &corev1.Service{}
	Expect(k8sClient.Get(ctx, loadBalancerName(aeroCluster), service)).To(Succeed())
	Expect(ptr.Deref(service.Spec.IPFamilyPolicy, "")).To(Equal(wantPolicy))
	Expect(service.Spec.IPFamilies).To(Equal(wantFamilies))
}

// loadBalancerIPv4Address waits for the LB Service's IPv4 ingress, its IPv4 IP or the hostname some clouds give
// instead, and returns it.
func loadBalancerIPv4Address(ctx goctx.Context, aeroCluster *asdbv1.AerospikeCluster) string {
	var address string

	Eventually(func(g Gomega) {
		service := &corev1.Service{}
		g.Expect(k8sClient.Get(ctx, loadBalancerName(aeroCluster), service)).To(Succeed())

		for _, ingress := range service.Status.LoadBalancer.Ingress {
			if ingress.Hostname != "" || (ingress.IP != "" && !isIPv6Address(ingress.IP)) {
				address = cmp.Or(ingress.Hostname, ingress.IP)
			}
		}

		g.Expect(address).ToNot(BeEmpty(), "LoadBalancer Service %s has no IPv4 ingress", service.Name)
	}, 5*time.Minute, 10*time.Second).Should(Succeed())

	return address
}

func validateLoadBalancerSvcDeleted(aeroCluster *asdbv1.AerospikeCluster) {
	Eventually(func() error {
		service := &corev1.Service{}

		err := k8sClient.Get(goctx.TODO(), loadBalancerName(aeroCluster), service)
		if errors.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("service still exists: %v", err)
	}, 10*time.Minute, 10*time.Second).Should(Succeed())
}

func getLBServiceObj(name, namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name + "-lb",
			Namespace: namespace,
			Labels: map[string]string{
				"external": "true",
			},
		},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer,
			Selector: map[string]string{
				asdbv1.AerospikeCustomResourceLabel: name,
			},
			Ports: []corev1.ServicePort{
				{
					Name: "aerospike",
					Port: 3000,
				},
			},
		},
	}
}
