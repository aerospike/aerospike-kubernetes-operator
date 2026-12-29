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

// createTLSProtocolsCluster creates the cluster from newTLSProtocolsCluster.
func createTLSProtocolsCluster(ctx context.Context, nsName types.NamespacedName, protocols string, fips bool) error {
	return envtests.K8sClient.Create(ctx, newTLSProtocolsCluster(nsName, protocols, fips))
}

// newTLSProtocolsCluster returns a TLS cluster on a server that accepts TLSv1.3, with the given protocols.
// With fips, it uses a PKIOnly cluster on the UBI image and sets service.enforce-fips to true.
func newTLSProtocolsCluster(nsName types.NamespacedName, protocols string, fips bool) *asdbv1.AerospikeCluster {
	var aeroCluster *asdbv1.AerospikeCluster

	if fips {
		aeroCluster = testCluster.CreatePKIAuthEnabledCluster(nsName, 2)
		aeroCluster.Spec.Image = testutil.BaseEnterpriseImage + "-ubi:" + tls13ServerVersion
		serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
		serviceConf[asdbv1.ConfKeyEnforceFIPS] = true
	} else {
		aeroCluster = testCluster.CreateBasicTLSCluster(nsName, 2)
		aeroCluster.Spec.Image = testutil.GetEnterpriseImage(tls13ServerVersion)
	}

	setTLSProtocols(aeroCluster.Spec.AerospikeConfig, protocols)

	return aeroCluster
}

// newFederalTLSProtocolsCluster returns a PKIOnly cluster on the federal image, with the given protocols.
func newFederalTLSProtocolsCluster(nsName types.NamespacedName, protocols string) *asdbv1.AerospikeCluster {
	aeroCluster := testCluster.CreatePKIAuthEnabledCluster(nsName, 2)
	aeroCluster.Spec.Image = testutil.LatestFederalImage

	setTLSProtocols(aeroCluster.Spec.AerospikeConfig, protocols)

	return aeroCluster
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
			err := createTLSProtocolsCluster(ctx, nsName, protocols, false)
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

	// FIPS mode ignores TLSv1 and TLSv1.1. Outside it, these values aren't checked. An empty wantMsg means the
	// value is accepted.
	DescribeTable("protocols by FIPS mode",
		func(fips bool, protocols, wantMsg string) {
			err := createTLSProtocolsCluster(ctx, nsName, protocols, fips)
			if wantMsg == "" {
				Expect(err).ToNot(HaveOccurred())
				return
			}

			Expect(err).To(HaveOccurred())
			envtests.NewStatusErrorMatcher().
				WithMessageSubstrings(testutil.WebhookErrorPrefix, wantMsg).
				Validate(err)
		},
		Entry("FIPS rejects TLSv1.1 only", true, "TLSv1.1", "leave none that FIPS mode allows"),
		Entry("FIPS rejects TLSv1 and TLSv1.1", true, "TLSv1,+TLSv1.1", "leave none that FIPS mode allows"),
		Entry("FIPS rejects an empty list", true, "TLSv1.2,-TLSv1.2", "leave none that FIPS mode allows"),
		Entry("FIPS rejects SSLv3 only", true, "SSLv3", "leave none that FIPS mode allows"),
		// The server reads only up to the first space, so it sees "TLSv1.1".
		Entry("FIPS rejects TLSv1.1 with TLSv1.2 after a space", true, "TLSv1.1 +TLSv1.2",
			"leave none that FIPS mode allows"),
		Entry("FIPS allows TLSv1.1 with TLSv1.3", true, "TLSv1.1,+TLSv1.3", ""),
		Entry("FIPS allows TLSv1.1 with TLSv1.2", true, "TLSv1.1,+TLSv1.2", ""),
		Entry("FIPS allows TLSv1.2", true, "TLSv1.2", ""),
		Entry("FIPS allows TLSv1.3", true, "TLSv1.3", ""),
		Entry("FIPS allows the default", true, tlsProtocolsA, ""),
		Entry("non-FIPS allows TLSv1.1 only", false, "TLSv1.1", ""),
		Entry("non-FIPS allows TLSv1.1 with TLSv1.3", false, "TLSv1.1,+TLSv1.3", ""),
		Entry("non-FIPS allows TLSv1.2 with TLSv1.3", false, tlsProtocolsB, ""),
		Entry("non-FIPS allows TLSv1.3", false, tlsProtocolsC, ""),
	)

	It("rejects TLSv1.1 only when enforce-fips is set only in the racks", func() {
		aeroCluster := newTLSProtocolsCluster(nsName, "TLSv1.1", true)

		serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
		delete(serviceConf, asdbv1.ConfKeyEnforceFIPS)

		aeroCluster.Spec.RackConfig.Racks = []asdbv1.Rack{
			{ID: 1, InputAerospikeConfig: enforceFIPSRackConfig()},
			{ID: 2, InputAerospikeConfig: enforceFIPSRackConfig()},
		}

		err := envtests.K8sClient.Create(ctx, aeroCluster)
		Expect(err).To(HaveOccurred())
		envtests.NewStatusErrorMatcher().
			WithMessageSubstrings(testutil.WebhookErrorPrefix, "leave none that FIPS mode allows").
			Validate(err)
	})

	// The webhook warns when FIPS mode will ignore TLSv1 or TLSv1.1 in protocols.
	DescribeTable("FIPS mode warning",
		func(fips bool, protocols string, wantWarn bool) {
			envtests.GlobalWarnings.Reset()

			aeroCluster := newTLSProtocolsCluster(nsName, protocols, fips)
			Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).To(Succeed())

			warning := ContainElement(ContainSubstring("TLSv1 and TLSv1.1 are ignored in FIPS mode"))
			if wantWarn {
				Expect(envtests.GlobalWarnings.Warnings).To(warning)
			} else {
				Expect(envtests.GlobalWarnings.Warnings).NotTo(warning)
			}
		},
		Entry("warns for FIPS with TLSv1.1 and TLSv1.3", true, "TLSv1.1,+TLSv1.3", true),
		Entry("warns for FIPS with all", true, "all", true),
		Entry("doesn't warn for FIPS with TLSv1.2", true, "TLSv1.2", false),
		Entry("doesn't warn outside FIPS with TLSv1.1 and TLSv1.2", false, "TLSv1.1,+TLSv1.2", false),
	)

	// The cluster is created with oldSpec, then the spec is updated to newSpec, which the server refuses.
	DescribeTable("protocols update to a value the server refuses",
		func(fips bool, oldSpec, newSpec, wantMsg string) {
			Expect(createTLSProtocolsCluster(ctx, nsName, oldSpec, fips)).To(Succeed())

			current, err := testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
			Expect(err).ToNot(HaveOccurred())

			setTLSProtocols(current.Spec.AerospikeConfig, newSpec)

			err = envtests.K8sClient.Update(ctx, current)
			Expect(err).To(HaveOccurred())
			envtests.NewStatusErrorMatcher().
				WithMessageSubstrings(testutil.WebhookErrorPrefix, wantMsg).
				Validate(err)
		},
		Entry("FIPS rejects TLSv1.2 to TLSv1.1", true, "TLSv1.2", "TLSv1.1",
			"leave none that FIPS mode allows"),
	)

	// Federal images always run in FIPS mode and have no enforce-fips setting.
	// The federal server starts with TLSv1.1 only, but no TLS handshake works.
	Context("with a federal image", func() {
		const (
			fipsErr  = "leave none that FIPS mode allows"
			fipsWarn = "TLSv1 and TLSv1.1 are ignored in FIPS mode"
		)

		DescribeTable("rejects protocols on create",
			func(protocols string) {
				err := envtests.K8sClient.Create(ctx, newFederalTLSProtocolsCluster(nsName, protocols))
				Expect(err).To(HaveOccurred())
				envtests.NewStatusErrorMatcher().
					WithMessageSubstrings(testutil.WebhookErrorPrefix, fipsErr).
					Validate(err)
			},
			Entry("TLSv1.1 only", "TLSv1.1"),
			Entry("TLSv1 and TLSv1.1", "TLSv1,+TLSv1.1"),
		)

		DescribeTable("accepts protocols on create",
			func(protocols string, wantWarn bool) {
				envtests.GlobalWarnings.Reset()

				aeroCluster := newFederalTLSProtocolsCluster(nsName, protocols)
				Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).To(Succeed())

				warning := ContainElement(ContainSubstring(fipsWarn))
				if wantWarn {
					Expect(envtests.GlobalWarnings.Warnings).To(warning)
				} else {
					Expect(envtests.GlobalWarnings.Warnings).NotTo(warning)
				}
			},
			Entry("the default, without a warning", tlsProtocolsA, false),
			Entry("TLSv1.2, without a warning", "TLSv1.2", false),
			Entry("TLSv1.1 with TLSv1.2, with a warning", "TLSv1.1,+TLSv1.2", true),
			Entry("all, with a warning", "all", true),
		)

		// Both old values share TLS 1.1 with the new one, so the shared version check alone allows the update.
		DescribeTable("rejects an update to TLSv1.1 only",
			func(oldSpec string) {
				Expect(envtests.K8sClient.Create(ctx, newFederalTLSProtocolsCluster(nsName, oldSpec))).To(Succeed())

				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
				Expect(err).ToNot(HaveOccurred())

				setTLSProtocols(current.Spec.AerospikeConfig, "TLSv1.1")

				err = envtests.K8sClient.Update(ctx, current)
				Expect(err).To(HaveOccurred())
				envtests.NewStatusErrorMatcher().
					WithMessageSubstrings(testutil.WebhookErrorPrefix, fipsErr).
					Validate(err)
			},
			Entry("from all", "all"),
			Entry("from TLSv1.1 with TLSv1.2", "TLSv1.1,+TLSv1.2"),
		)
	})

	// updateTLSProtocols returns a table body. The cluster is created with oldSpec, status is set to applied
	// (the value nodes last ran), and the spec is then updated to newSpec.
	updateTLSProtocols := func(fips bool) func(applied, oldSpec, newSpec string, wantErr bool) {
		return func(applied, oldSpec, newSpec string, wantErr bool) {
			Expect(createTLSProtocolsCluster(ctx, nsName, oldSpec, fips)).To(Succeed())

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
		}
	}

	DescribeTable("protocols update", updateTLSProtocols(false),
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
		Entry("rejects a change sharing only TLS 1.1", "TLSv1.1,+TLSv1.3", "TLSv1.1,+TLSv1.3", "all", true),
	)

	DescribeTable("protocols update in FIPS mode", updateTLSProtocols(true),
		Entry("rejects a change sharing only TLS 1.1, which FIPS mode ignores",
			"TLSv1.1,+TLSv1.3", "TLSv1.1,+TLSv1.3", "all", true),
	)

	It("rejects rolling back to 8.2.0 while protocols names TLSv1.3", func() {
		Expect(createTLSProtocolsCluster(ctx, nsName, "TLSv1.2,+tlsv1.3", false)).To(Succeed())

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
