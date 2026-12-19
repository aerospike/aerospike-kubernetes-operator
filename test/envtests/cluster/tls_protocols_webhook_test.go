package cluster

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

// Values from the TLS 1.3 rollout: A is the default, B allows both versions, C is TLS 1.3 only.
const (
	tlsProtocolsA = ""
	tlsProtocolsB = "TLSv1.2,+TLSv1.3"
	tlsProtocolsC = "TLSv1.3"

	// tlsNotReconciled marks a cluster that never completed a reconcile, so status has no Aerospike config.
	tlsNotReconciled = "<none>"

	// tls13ServerVersion is the first server version that accepts TLSv1.3 in protocols.
	tls13ServerVersion = "8.2.1.0"
)

// createTLSProtocolsCluster creates a TLS cluster on a server that accepts TLSv1.3, with the given protocols.
func createTLSProtocolsCluster(ctx context.Context, nsName types.NamespacedName, protocols string) error {
	aeroCluster := testCluster.CreateBasicTLSCluster(nsName, 2)
	aeroCluster.Spec.Image = testutil.GetEnterpriseImage(tls13ServerVersion)
	setTLSProtocols(aeroCluster.Spec.AerospikeConfig, protocols)

	return envtests.K8sClient.Create(ctx, aeroCluster)
}

// setTLSProtocols sets protocols on the first tls block of conf, or removes it for the default.
func setTLSProtocols(conf *asdbv1.AerospikeConfigSpec, protocols string) {
	network := conf.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
	block := network[asdbv1.ConfKeyNetworkTLS].([]interface{})[0].(map[string]interface{})

	if protocols == tlsProtocolsA {
		delete(block, "protocols")
		return
	}

	block["protocols"] = protocols
}

var _ = Describe("TLS protocols webhook validation", func() {
	ctx := context.TODO()

	var nsName types.NamespacedName

	BeforeEach(func() {
		nsName = uniqueNamespacedName("tls-protocols")
	})

	AfterEach(func() {
		deleteCluster(ctx, nsName)
	})

	// wantMsg is empty for a value the server starts with.
	DescribeTable("protocols on create",
		func(protocols, wantMsg string) {
			err := createTLSProtocolsCluster(ctx, nsName, protocols)
			if wantMsg == "" {
				Expect(err).ToNot(HaveOccurred())
				return
			}

			Expect(err).To(HaveOccurred())
			envtests.NewStatusErrorMatcher().
				WithMessageSubstrings(testutil.WebhookErrorPrefix, wantMsg).
				Validate(err)
		},
		Entry("rejects an entry without a + or - prefix once the list is set", "TLSv1.2,TLSv1.3",
			"needs a + or - prefix"),
		Entry("rejects an unknown protocol without a prefix once the list is set", "TLSv1.2,TLSv13",
			`entry "TLSv13" needs a + or - prefix`),
		Entry("accepts an unknown protocol, which is left to the server", "TLSv1.2,+TLSv1.4", ""),
		Entry("accepts an empty entry, which the server skips", "TLSv1.2,,+TLSv1.3", ""),
		Entry("accepts SSLv3, which the server ignores", "TLSv1.2,+SSLv3", ""),
		Entry("accepts an entry without a prefix while the list is empty", "-TLSv1.2,TLSv1.3", ""),
		// The server's config file parser keeps a value up to the first whitespace.
		Entry("accepts text after a space, which the server drops", "TLSv1.2 TLSv1.3", ""),
		Entry("accepts an entry after a space, which the server drops", "TLSv1.2, +TLSv1.1", ""),
		Entry("rejects an entry without a prefix before a space", "TLSv1.2,TLSv1.1 ,TLSv13",
			`entry "TLSv1.1" needs a + or - prefix`),
	)

	// The cluster is created with oldSpec, status is set to applied (the value nodes last ran), and the spec
	// is then updated to newSpec.
	DescribeTable("protocols update",
		func(applied, oldSpec, newSpec string, wantErr bool) {
			Expect(createTLSProtocolsCluster(ctx, nsName, oldSpec)).To(Succeed())

			current, err := testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
			Expect(err).ToNot(HaveOccurred())

			if applied != tlsNotReconciled {
				statusSpec, copyErr := asdbv1.CopySpecToStatus(&current.Spec)
				Expect(copyErr).ToNot(HaveOccurred())

				current.Status.AerospikeClusterStatusSpec = *statusSpec
				setTLSProtocols(current.Status.AerospikeConfig, applied)

				for idx := range current.Status.RackConfig.Racks {
					setTLSProtocols(&current.Status.RackConfig.Racks[idx].AerospikeConfig, applied)
				}

				Expect(envtests.K8sClient.Status().Update(ctx, current)).To(Succeed())
			}

			current, err = testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
			Expect(err).ToNot(HaveOccurred())

			setTLSProtocols(current.Spec.AerospikeConfig, newSpec)

			err = envtests.K8sClient.Update(ctx, current)
			if !wantErr {
				Expect(err).ToNot(HaveOccurred())
				return
			}

			Expect(err).To(HaveOccurred())
			envtests.NewStatusErrorMatcher().
				WithMessageSubstrings(testutil.WebhookErrorPrefix, "share no TLS version").
				Validate(err)
		},
		Entry("allows A to B", tlsProtocolsA, tlsProtocolsA, tlsProtocolsB, false),
		Entry("allows B to C", tlsProtocolsB, tlsProtocolsB, tlsProtocolsC, false),
		Entry("allows C to B", tlsProtocolsC, tlsProtocolsC, tlsProtocolsB, false),
		Entry("allows B to A", tlsProtocolsB, tlsProtocolsB, tlsProtocolsA, false),
		Entry("allows all to A", "all", "all", tlsProtocolsA, false),
		Entry("allows a change to an unknown protocol, which isn't checked", tlsProtocolsA, tlsProtocolsA,
			"TLSv1.4", false),
		Entry("allows going back to the applied value", tlsProtocolsA, tlsProtocolsC, tlsProtocolsA, false),
		Entry("allows any change before the first reconcile", tlsNotReconciled, tlsProtocolsA, tlsProtocolsC, false),
		Entry("rejects A to C", tlsProtocolsA, tlsProtocolsA, tlsProtocolsC, true),
		Entry("rejects C to A", tlsProtocolsC, tlsProtocolsC, tlsProtocolsA, true),
		Entry("rejects A to C in lower case, as the server ignores case", tlsProtocolsA, tlsProtocolsA, "tlsv1.3", true),
		Entry("rejects all to C", "all", "all", tlsProtocolsC, true),
		Entry("rejects C to A while B to C rolls out", tlsProtocolsB, tlsProtocolsC, tlsProtocolsA, true),
		Entry("rejects B to C while A to B rolls out", tlsProtocolsA, tlsProtocolsB, tlsProtocolsC, true),
		Entry("rejects a change sharing only TLS 1.1, which FIPS mode ignores",
			"TLSv1.1,+TLSv1.3", "TLSv1.1,+TLSv1.3", "all", true),
	)

	It("rejects rolling back to 8.2.0 while protocols names TLSv1.3", func() {
		Expect(createTLSProtocolsCluster(ctx, nsName, "TLSv1.2,+tlsv1.3")).To(Succeed())

		current, err := testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
		Expect(err).ToNot(HaveOccurred())

		current.Spec.Image = testutil.GetEnterpriseImage("8.2.0.0")

		err = envtests.K8sClient.Update(ctx, current)
		Expect(err).To(HaveOccurred())
		envtests.NewStatusErrorMatcher().
			WithMessageSubstrings(testutil.WebhookErrorPrefix, "TLSv1.3 requires Aerospike Server >= 8.2.1").
			Validate(err)
	})
})
