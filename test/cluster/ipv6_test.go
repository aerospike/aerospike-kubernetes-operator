package cluster

import (
	"cmp"
	goctx "context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	as "github.com/aerospike/aerospike-client-go/v8"
	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	aerospikecluster "github.com/aerospike/aerospike-kubernetes-operator/v4/internal/controller/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	"github.com/aerospike/aerospike-management-lib/deployment"
)

// Info commands.
const (
	// infoEndpoints returns the server's configured service, heartbeat and fabric addresses.
	infoEndpoints = "endpoints"
	infoNode      = "node"
)

// These tests need a dual-stack K8s cluster with IPv4 as the primary family.
var _ = Describe(
	"IPv6", func() {
		ctx := goctx.TODO()
		clusterName := fmt.Sprintf("ipv6-%d", GinkgoParallelProcess())
		clusterNamespacedName := test.GetNamespacedName(clusterName, namespace)

		BeforeEach(
			func() {
				dualStack, err := isDualStackCluster(ctx)
				Expect(err).ToNot(HaveOccurred())

				if !dualStack {
					Skip("needs a dual-stack K8s cluster")
				}
			},
		)

		AfterEach(
			func() {
				aeroCluster := &asdbv1.AerospikeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      clusterNamespacedName.Name,
						Namespace: clusterNamespacedName.Namespace,
					},
				}

				Expect(DeleteCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())
				Expect(CleanupPVC(k8sClient, aeroCluster.Namespace, aeroCluster.Name)).ToNot(HaveOccurred())
			},
		)

		Context(
			"When advertise-ipv6 is set", func() {
				DescribeTable(
					"Should advertise both families, primary first",
					func(networkPolicy asdbv1.AerospikeNetworkPolicy, multiPodPerHost, enableTLS bool) {
						aeroCluster := getAerospikeClusterSpecWithNetworkPolicy(
							clusterNamespacedName, &networkPolicy, multiPodPerHost, enableTLS,
						)
						useCustomInitImage(aeroCluster)
						setAdvertiseIPv6(aeroCluster, true)

						if !multiPodPerHost {
							randomizeServicePorts(aeroCluster, enableTLS, GinkgoParallelProcess())
						}

						Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

						validateServiceIPFamilies(ctx, clusterNamespacedName, true)
						validateAdvertisedAddresses(ctx, clusterNamespacedName, true)
					},
					Entry(
						"default network policy with MultiPodPerHost and TLS",
						asdbv1.AerospikeNetworkPolicy{}, true, true,
					),
					Entry(
						"default network policy with SinglePodPerHost and non-TLS",
						asdbv1.AerospikeNetworkPolicy{}, false, false,
					),
					// Alternate access stays hostExternal so the per-pod Service the test connects through exists.
					Entry(
						"pod network access",
						asdbv1.AerospikeNetworkPolicy{
							AccessType:    asdbv1.AerospikeNetworkTypePod,
							TLSAccessType: asdbv1.AerospikeNetworkTypePod,
						}, true, false,
					),
				)
			},
		)

		Context(
			"When advertise-ipv6 is toggled", func() {
				It(
					"Should warm-restart asd and update the Services", func() {
						aeroCluster := CreateAerospikeClusterPost640(clusterNamespacedName, 2, latestImage)
						useCustomInitImage(aeroCluster)
						// Dynamic config update doesn't change the client advertised addresses. The server
						// builds its client-facing address lists only at startup.
						aeroCluster.Spec.EnableDynamicConfigUpdate = ptr.To(true)

						Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

						validatePodIPsEnv(ctx, clusterNamespacedName)
						validateServiceIPFamilies(ctx, clusterNamespacedName, false)
						validateAdvertisedAddresses(ctx, clusterNamespacedName, false)

						By("Enabling advertise-ipv6")
						toggleAdvertiseIPv6(ctx, clusterNamespacedName, true)

						By("Scaling up")

						aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())

						aeroCluster.Spec.Size = 3
						Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

						validateServiceIPFamilies(ctx, clusterNamespacedName, true)
						validateAdvertisedAddresses(ctx, clusterNamespacedName, true)

						By("Disabling advertise-ipv6")
						toggleAdvertiseIPv6(ctx, clusterNamespacedName, false)
					},
				)
			},
		)

		Context(
			"When using hostNetwork", func() {
				It(
					"Should update heartbeat and fabric addresses when advertise-ipv6 is toggled", func() {
						aeroCluster := CreateAerospikeClusterPost640(clusterNamespacedName, 2, latestImage)
						useCustomInitImage(aeroCluster)
						aeroCluster.Spec.PodSpec.MultiPodPerHost = ptr.To(false)
						aeroCluster.Spec.PodSpec.HostNetwork = true
						randomizeServicePorts(aeroCluster, true, GinkgoParallelProcess())

						Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

						validateAdvertisedAddresses(ctx, clusterNamespacedName, false)
						validateHeartbeatAndFabricAddresses(ctx, clusterNamespacedName, false)

						By("Enabling advertise-ipv6")
						toggleAdvertiseIPv6(ctx, clusterNamespacedName, true)
						validateHeartbeatAndFabricAddresses(ctx, clusterNamespacedName, true)

						By("Disabling advertise-ipv6")
						toggleAdvertiseIPv6(ctx, clusterNamespacedName, false)
						validateHeartbeatAndFabricAddresses(ctx, clusterNamespacedName, false)
					},
				)
			},
		)
	},
)

// validateHeartbeatAndFabricAddresses checks each hostNetwork pod configures heartbeat and fabric with its pod
// IPs, primary first and IPv6 only with advertise-ipv6.
func validateHeartbeatAndFabricAddresses(
	ctx goctx.Context, clusterNamespacedName types.NamespacedName, advertiseIPv6 bool,
) {
	aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	podList, err := getClusterPodList(k8sClient, ctx, aeroCluster)
	Expect(err).ToNot(HaveOccurred())

	for podIndex := range podList.Items {
		pod := &podList.Items[podIndex]
		Expect(pod.Status.PodIPs).To(HaveLen(2), "pod %s should have IPs of both families", pod.Name)

		endpointsMap := getEndpointsInfo(aeroCluster, pod)
		expected := expectedAdvertisedIPs(ctx, pod, asdbv1.AerospikeNetworkTypePod, advertiseIPv6)

		for _, stanza := range []string{asdbv1.ConfKeyNetworkHeartbeat, asdbv1.ConfKeyNetworkFabric} {
			Expect(endpointHosts(aerospikecluster.GetEndpointsFromInfo(stanza, "", endpointsMap))).To(
				Equal(expected), "pod %s %s addresses", pod.Name, stanza,
			)

			// Present only when the stanza has a TLS port.
			if tlsEndpoints := aerospikecluster.GetEndpointsFromInfo(stanza, "tls", endpointsMap); tlsEndpoints != nil {
				Expect(endpointHosts(tlsEndpoints)).To(Equal(expected), "pod %s %s tls-addresses", pod.Name, stanza)
			}
		}
	}
}

// validatePodIPsEnv checks MY_POD_IPS, which akoinit reads the pod IPs from, matches each pod's status.podIPs.
func validatePodIPsEnv(ctx goctx.Context, clusterNamespacedName types.NamespacedName) {
	aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	podList, err := getClusterPodList(k8sClient, ctx, aeroCluster)
	Expect(err).ToNot(HaveOccurred())

	for podIndex := range podList.Items {
		pod := &podList.Items[podIndex]
		Expect(pod.Status.PodIPs).To(HaveLen(2), "pod %s should have IPs of both families", pod.Name)

		podIPs := make([]string, 0, len(pod.Status.PodIPs))
		for _, podIP := range pod.Status.PodIPs {
			podIPs = append(podIPs, podIP.IP)
		}

		stdout, _, err := utils.Exec(
			utils.GetNamespacedName(pod), asdbv1.AerospikeServerContainerName,
			[]string{"printenv", "MY_POD_IPS"}, k8sClientSet, cfg,
		)
		Expect(err).ToNot(HaveOccurred(), "pod %s", pod.Name)
		Expect(strings.TrimSpace(stdout)).To(Equal(strings.Join(podIPs, ",")), "pod %s MY_POD_IPS", pod.Name)
	}
}

// TODO: remove once an aerospike-kubernetes-init release with IPv6 support is the operator default.
func useCustomInitImage(aeroCluster *asdbv1.AerospikeCluster) {
	if aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec == nil {
		aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec = &asdbv1.AerospikeInitContainerSpec{}
	}

	initSpec := aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec
	initSpec.ImageRegistryNamespace = ptr.To("abhishekdwivedi3060")
	initSpec.ImageNameAndTag = "aerospike-kubernetes-init:2.6.0-dev2"
}

func setAdvertiseIPv6(aeroCluster *asdbv1.AerospikeCluster, enabled bool) {
	aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})[asdbv1.ConfKeyAdvertiseIPv6] =
		enabled
}

func toggleAdvertiseIPv6(ctx goctx.Context, clusterNamespacedName types.NamespacedName, enabled bool) {
	aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	podPIDMap, err := getPodIDs(ctx, aeroCluster)
	Expect(err).ToNot(HaveOccurred())

	setAdvertiseIPv6(aeroCluster, enabled)
	Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

	validateServerRestart(ctx, aeroCluster, podPIDMap, asdbv1.OperationWarmRestart)
	validateServiceIPFamilies(ctx, clusterNamespacedName, enabled)
	validateAdvertisedAddresses(ctx, clusterNamespacedName, enabled)
}

// isDualStackCluster reports whether any K8s node has pod IP ranges of both families.
func isDualStackCluster(ctx goctx.Context) (bool, error) {
	nodeList := &corev1.NodeList{}
	if err := k8sClient.List(ctx, nodeList); err != nil {
		return false, err
	}

	for idx := range nodeList.Items {
		// Keyed by "is IPv6".
		families := map[bool]bool{}

		for _, cidr := range nodeList.Items[idx].Spec.PodCIDRs {
			if ip, _, err := net.ParseCIDR(cidr); err == nil {
				families[ip.To4() == nil] = true
			}
		}

		if len(families) == 2 {
			return true, nil
		}
	}

	return false, nil
}

// validateServiceIPFamilies checks the headless and per-pod Services are dual-stack only while advertise-ipv6 is
// set.
func validateServiceIPFamilies(ctx goctx.Context, clusterNamespacedName types.NamespacedName, advertiseIPv6 bool) {
	wantPolicy := corev1.IPFamilyPolicySingleStack
	wantFamilies := []corev1.IPFamily{corev1.IPv4Protocol}

	if advertiseIPv6 {
		wantPolicy = corev1.IPFamilyPolicyPreferDualStack
		wantFamilies = []corev1.IPFamily{corev1.IPv4Protocol, corev1.IPv6Protocol}
	}

	aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	serviceNames := make([]string, 0, len(aeroCluster.Status.Pods)+1)
	serviceNames = append(serviceNames, aeroCluster.Name)

	for podName := range aeroCluster.Status.Pods {
		serviceNames = append(serviceNames, podName)
	}

	for _, serviceName := range serviceNames {
		service := &corev1.Service{}

		err := k8sClient.Get(ctx, types.NamespacedName{Name: serviceName, Namespace: aeroCluster.Namespace}, service)
		// Per-pod Services exist only for node-network access with MultiPodPerHost.
		if errors.IsNotFound(err) && serviceName != aeroCluster.Name {
			continue
		}

		Expect(err).ToNot(HaveOccurred())
		Expect(ptr.Deref(service.Spec.IPFamilyPolicy, "")).To(Equal(wantPolicy), "service %s", serviceName)
		Expect(service.Spec.IPFamilies).To(Equal(wantFamilies), "service %s", serviceName)
	}
}

// validateAdvertisedAddresses checks each pod's configured access addresses and its pod status against the
// expected IPs and, with advertise-ipv6, that the IPv6 address the tests connect through reaches the pod.
func validateAdvertisedAddresses(ctx goctx.Context, clusterNamespacedName types.NamespacedName, advertiseIPv6 bool) {
	aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	podList, err := getClusterPodList(k8sClient, ctx, aeroCluster)
	Expect(err).ToNot(HaveOccurred())

	networkPolicy := aeroCluster.Spec.AerospikeNetworkPolicy
	tlsName := getServiceTLSName(aeroCluster)
	connectAddress := connectAddressName(aeroCluster)

	for podIndex := range podList.Items {
		pod := &podList.Items[podIndex]
		endpointsMap := getEndpointsInfo(aeroCluster, pod)
		summary := aeroCluster.Status.Pods[pod.Name].Aerospike

		addresses := []struct {
			name        string
			networkType asdbv1.AerospikeNetworkType
			status      []string
		}{
			{"access", networkPolicy.AccessType, summary.AccessEndpoints},
			{"alternate-access", networkPolicy.AlternateAccessType, summary.AlternateAccessEndpoints},
			{"tls-access", networkPolicy.TLSAccessType, summary.TLSAccessEndpoints},
			{"tls-alternate-access", networkPolicy.TLSAlternateAccessType, summary.TLSAlternateAccessEndpoints},
		}

		// TLS addresses exist only with a service TLS name.
		if tlsName == "" {
			addresses = addresses[:2]
		}

		for _, address := range addresses {
			expected := expectedAdvertisedIPs(ctx, pod, address.networkType, advertiseIPv6)

			configured := aerospikecluster.GetEndpointsFromInfo(asdbv1.ConfKeyService, address.name, endpointsMap)
			Expect(endpointHosts(configured)).To(Equal(expected), "pod %s %s-address", pod.Name, address.name)
			Expect(endpointHosts(address.status)).To(Equal(expected), "pod %s status %s", pod.Name, address.name)
		}

		if advertiseIPv6 && connectAddress != "" {
			// The server reports the node ID in upper case without leading zeros.
			nodeID := strings.ToUpper(strings.TrimLeft(summary.NodeID, "0"))
			endpoints := aerospikecluster.GetEndpointsFromInfo(asdbv1.ConfKeyService, connectAddress, endpointsMap)

			// getClientPolicy sets TLS and, for alternate access, the client's alternate-address option.
			validateIPv6Reachable(getClientPolicy(aeroCluster, k8sClient), tlsName, endpoints, pod.Name, nodeID)
		}
	}
}

// connectAddressName returns the access address name of --connect-through-network-type, picked as
// getClientPolicy does, or "" when neither access nor alternate access uses that network type.
func connectAddressName(aeroCluster *asdbv1.AerospikeCluster) string {
	networkPolicy := aeroCluster.Spec.AerospikeNetworkPolicy
	accessType, alternateAccessType, prefix := networkPolicy.AccessType, networkPolicy.AlternateAccessType, ""

	if getServiceTLSName(aeroCluster) != "" {
		accessType, alternateAccessType, prefix = networkPolicy.TLSAccessType, networkPolicy.TLSAlternateAccessType, "tls-"
	}

	networkType := asdbv1.AerospikeNetworkType(*defaultNetworkType)

	if networkType == accessType {
		return prefix + "access"
	}

	if networkType == alternateAccessType {
		return prefix + "alternate-access"
	}

	return ""
}

// validateIPv6Reachable connects to the IPv6 endpoint and checks it reaches the given node. The test runner
// needs an IPv6 route to the K8s nodes.
func validateIPv6Reachable(policy *as.ClientPolicy, tlsName string, endpoints []string, podName, nodeID string) {
	for _, endpoint := range endpoints {
		host, port, err := net.SplitHostPort(endpoint)
		Expect(err).ToNot(HaveOccurred(), "endpoint %q", endpoint)

		if !isIPv6Address(host) {
			continue
		}

		portNum, err := strconv.Atoi(port)
		Expect(err).ToNot(HaveOccurred(), "endpoint %q", endpoint)

		asConn := &deployment.ASConn{
			AerospikeHostName: host, AerospikePort: portNum, AerospikeTLSName: tlsName, Log: logger,
		}

		res, err := runInfo(policy, asConn, infoNode)
		Expect(err).ToNot(HaveOccurred(), "pod %s endpoint %s", podName, endpoint)
		Expect(res[infoNode]).To(Equal(nodeID), "pod %s endpoint %s", podName, endpoint)
	}
}

// getEndpointsInfo returns the pod's parsed endpoints info.
func getEndpointsInfo(aeroCluster *asdbv1.AerospikeCluster, pod *corev1.Pod) map[string]string {
	asConn, err := newAsConn(logger, aeroCluster, pod, k8sClient)
	Expect(err).ToNot(HaveOccurred())

	res, err := runInfo(getClientPolicy(aeroCluster, k8sClient), asConn, infoEndpoints)
	Expect(err).ToNot(HaveOccurred())

	endpointsMap, err := deployment.ParseInfoIntoMap(res[infoEndpoints], ";", "=")
	Expect(err).ToNot(HaveOccurred())

	return endpointsMap
}

// expectedAdvertisedIPs mirrors the init container: one address per family, the host IP's family first,
// and IPv6 only with advertise-ipv6.
func expectedAdvertisedIPs(
	ctx goctx.Context, pod *corev1.Pod, networkType asdbv1.AerospikeNetworkType, advertiseIPv6 bool,
) []string {
	var ips []string

	switch networkType { //nolint:exhaustive // the tests use only these types
	case asdbv1.AerospikeNetworkTypePod:
		for _, podIP := range pod.Status.PodIPs {
			ips = append(ips, podIP.IP)
		}

	case asdbv1.AerospikeNetworkTypeHostInternal, asdbv1.AerospikeNetworkTypeHostExternal:
		node := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pod.Spec.NodeName}, node)).ToNot(HaveOccurred())

		// Keyed by "is IPv6"; the last address of each type and family wins, as in the init container.
		nodeIPs := map[corev1.NodeAddressType]map[bool]string{corev1.NodeInternalIP: {}, corev1.NodeExternalIP: {}}

		for _, address := range node.Status.Addresses {
			ip := net.ParseIP(address.Address)

			// Canonical text, as the server reports it: GKE lists node IPv6 in long form, e.g. 2600:...:0:2:0:0.
			if byFamily, ok := nodeIPs[address.Type]; ok && ip != nil {
				byFamily[ip.To4() == nil] = ip.String()
			}
		}

		primaryIPv6 := isIPv6Address(pod.Status.HostIP)
		internal, external := nodeIPs[corev1.NodeInternalIP], nodeIPs[corev1.NodeExternalIP]

		// Same fallbacks as the init container: internal IPs stand in for external ones only when the
		// node has no external IP that can be advertised.
		internal[primaryIPv6] = cmp.Or(internal[primaryIPv6], pod.Status.HostIP)

		if external[false] == "" && (!advertiseIPv6 || external[true] == "") {
			external[primaryIPv6] = cmp.Or(external[primaryIPv6], pod.Status.HostIP)
			external[!primaryIPv6] = cmp.Or(external[!primaryIPv6], internal[!primaryIPv6])
		}

		byFamily := internal
		if networkType == asdbv1.AerospikeNetworkTypeHostExternal {
			byFamily = external
		}

		for _, ipv6 := range []bool{primaryIPv6, !primaryIPv6} {
			if ip := byFamily[ipv6]; ip != "" {
				ips = append(ips, ip)
			}
		}

	default:
		Fail(fmt.Sprintf("unsupported network type %s", networkType))
	}

	if !advertiseIPv6 {
		ips = slices.DeleteFunc(ips, isIPv6Address)
	}

	return ips
}

func endpointHosts(endpoints []string) []string {
	hosts := make([]string, 0, len(endpoints))

	for _, endpoint := range endpoints {
		host, _, err := net.SplitHostPort(endpoint)
		Expect(err).ToNot(HaveOccurred(), "endpoint %q", endpoint)

		hosts = append(hosts, host)
	}

	return hosts
}

func isIPv6Address(addr string) bool {
	ip := net.ParseIP(addr)
	return ip != nil && ip.To4() == nil
}
