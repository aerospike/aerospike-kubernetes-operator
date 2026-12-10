package cluster

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

// A server version the operator has no config schema for is rejected unless one of two
// switches applies. The cluster's spec.validationPolicy.allowConfigSchemaFallback validates
// it against the nearest lower schema of the same major version. The operator's
// ALLOW_UNVALIDATED_AEROSPIKE_VERSIONS setting lets it run without a schema.
var _ = Describe("Config schema fallback and skip webhook validation", func() {
	const (
		clusterName = "schema-fallback-skip"

		// A server version is epoch.major.minor.patch. These versions will never get a
		// schema of their own: a minor of a major that has schemas, a major that has
		// none, and an epoch that has none.
		minorWithoutSchema = "8.2.99.0"
		majorWithoutSchema = "8.99.0.0"
		epochWithoutSchema = "99.0.0.0"
		// Dev builds of versions without a schema: one of minorWithoutSchema, and one
		// of a major that has no schema.
		devBuild      = minorWithoutSchema + "-17-gcac8d417d"
		otherDevBuild = "8.3.99.0-4-g1f2e3d4c5"
		// A parameter no schema has.
		devParameter = "dev-build-parameter"

		noSchemaWarning     = "has no config schema"
		fallbackWarning     = "has no config schema; validating it against the 8."
		notValidatedWarning = "has no config schema; aerospikeConfig is not validated"
		// The rejection of a version without a schema is the management lib's, as it
		// was before the fallback and the skip existed.
		unsupported = "failed to get aerospike config schema for version %s: unsupported version"
	)

	ctx := context.TODO()
	clusterNamespacedName := uniqueNamespacedName(clusterName)

	newCluster := func(version string) *asdbv1.AerospikeCluster {
		return testCluster.CreateAerospikeClusterPost640(
			clusterNamespacedName, 1, testutil.GetEnterpriseImage(version),
		)
	}

	serviceConfig := func(aeroCluster *asdbv1.AerospikeCluster) map[string]interface{} {
		return aeroCluster.Spec.AerospikeConfig.Value["service"].(map[string]interface{})
	}

	withDevParameter := func(aeroCluster *asdbv1.AerospikeCluster) *asdbv1.AerospikeCluster {
		serviceConfig(aeroCluster)[devParameter] = true

		return aeroCluster
	}

	withFallback := func(aeroCluster *asdbv1.AerospikeCluster) *asdbv1.AerospikeCluster {
		aeroCluster.Spec.ValidationPolicy = &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: true}

		return aeroCluster
	}

	// clusterOn returns a cluster on version, with the fallback allowed when allowFallback is set.
	clusterOn := func(version string, allowFallback bool) *asdbv1.AerospikeCluster {
		if allowFallback {
			return withFallback(newCluster(version))
		}

		return newCluster(version)
	}

	create := func(aeroCluster *asdbv1.AerospikeCluster) error {
		return envtests.WarningK8sClient.Create(ctx, aeroCluster)
	}

	// updateCluster applies change to the stored cluster and sends the update.
	updateCluster := func(change func(*asdbv1.AerospikeCluster)) error {
		current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
		Expect(err).NotTo(HaveOccurred())

		change(current)

		envtests.GlobalWarnings.Reset()

		return envtests.WarningK8sClient.Update(ctx, current)
	}

	// moveTo changes the image of the stored cluster to version.
	moveTo := func(version string) error {
		return updateCluster(func(current *asdbv1.AerospikeCluster) {
			current.Spec.Image = testutil.GetEnterpriseImage(version)
		})
	}

	// moveToWithFallback changes the image of the stored cluster to version and sets
	// its fallback field.
	moveToWithFallback := func(version string, allowFallback bool) error {
		return updateCluster(func(current *asdbv1.AerospikeCluster) {
			current.Spec.Image = testutil.GetEnterpriseImage(version)
			current.Spec.ValidationPolicy = &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: allowFallback}
		})
	}

	unsupportedVersion := func(version string) string {
		return fmt.Sprintf(unsupported, version)
	}

	expectRejected := func(err error, substrings ...string) {
		Expect(err).To(HaveOccurred())

		envtests.NewStatusErrorMatcher().
			WithMessageSubstrings(append([]string{testutil.WebhookErrorPrefix}, substrings...)...).
			Validate(err)
	}

	allowUnvalidatedVersions := func(allow string) {
		GinkgoT().Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, allow)
	}

	BeforeEach(func() {
		envtests.GlobalWarnings.Reset()
	})

	AfterEach(func() {
		deleteCluster(ctx, clusterNamespacedName)
	})

	Context("Deploy validation", func() {
		Context("spec.validationPolicy.allowConfigSchemaFallback", func() {
			Context("negative", func() {
				It("rejects a version without its own schema when the fallback is off, with the same error as before",
					func() {
						expectRejected(create(newCluster(minorWithoutSchema)),
							"aerospikeConfig not valid", unsupportedVersion(minorWithoutSchema))
					})

				DescribeTable("rejects a version with no lower schema to fall back to",
					func(version string) {
						expectRejected(create(withFallback(newCluster(version))), unsupportedVersion(version))
					},
					Entry("a major version without any schema", majorWithoutSchema),
					Entry("an epoch without any schema", epochWithoutSchema),
				)

				It("still validates the config against the lower version's schema", func() {
					aeroCluster := withFallback(newCluster(minorWithoutSchema))
					serviceConfig(aeroCluster)["no-such-parameter"] = 1

					expectRejected(create(aeroCluster),
						"aerospikeConfig not valid: generated config not valid for version 8.",
						"no-such-parameter")
				})
			})

			Context("positive", func() {
				DescribeTable("admits a version that has its own schema without a schema warning",
					func(allowFallback bool) {
						Expect(create(clusterOn("", allowFallback))).To(Succeed())
						Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(noSchemaWarning)))
					},
					Entry("with the fallback off", false),
					Entry("with the fallback on, which then has no effect", true),
				)

				It("admits a minor version without its own schema with a warning", func() {
					Expect(create(withFallback(newCluster(minorWithoutSchema)))).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(SatisfyAll(
						ContainSubstring("aerospike server version 8.2.99.0 "+fallbackWarning),
						ContainSubstring(configschema.FallbackField),
					)))
				})

				// The policy is sent as a plain map, so the request carries only the fallback
				// whatever the Go type serialises: such a manifest has to pass the CRD.
				It("accepts a validation policy that sets only the fallback", func() {
					content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(
						withFallback(newCluster(minorWithoutSchema)))
					Expect(err).NotTo(HaveOccurred())

					manifest := &unstructured.Unstructured{Object: content}
					manifest.SetGroupVersionKind(asdbv1.GroupVersion.WithKind("AerospikeCluster"))

					unstructured.RemoveNestedField(manifest.Object, "spec", "validationPolicy", "skipWorkDirValidate")

					policy, found, err := unstructured.NestedMap(manifest.Object, "spec", "validationPolicy")
					Expect(err).NotTo(HaveOccurred())
					Expect(found).To(BeTrue())
					Expect(policy).To(Equal(map[string]interface{}{"allowConfigSchemaFallback": true}))

					Expect(envtests.K8sClient.Create(ctx, manifest)).To(Succeed())
				})
			})
		})

		Context("ALLOW_UNVALIDATED_AEROSPIKE_VERSIONS (operator setting)", func() {
			BeforeEach(func() {
				allowUnvalidatedVersions("true")
			})

			Context("negative", func() {
				It("still validates a version that has a schema", func() {
					expectRejected(create(withDevParameter(newCluster(""))),
						"aerospikeConfig not valid", devParameter)
				})

				// The replication factor rule is the operator's own and needs no schema.
				It("still applies the operator's own config rules", func() {
					aeroCluster := newCluster(devBuild)
					namespaces := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					namespace := namespaces[0].(map[string]interface{})
					namespace[asdbv1.ConfKeyStrongConsistency] = true
					namespace[asdbv1.ConfKeyReplicationFactor] = 3

					expectRejected(create(aeroCluster),
						"strong-consistency namespace replication-factor 3 cannot be more than cluster size 1")
				})

				It("validates against the fallback schema when the cluster allows the fallback", func() {
					expectRejected(create(withDevParameter(withFallback(newCluster(devBuild)))),
						"aerospikeConfig not valid", devParameter)
				})
			})

			Context("positive", func() {
				It("admits a version without a schema, with a warning", func() {
					Expect(create(withDevParameter(newCluster(devBuild)))).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(SatisfyAll(
						ContainSubstring("aerospike server version 8.2.99.0 "+notValidatedWarning),
						ContainSubstring("every config change is applied by a rolling restart"),
						ContainSubstring(asdbv1.AllowUnvalidatedVersionsEnvVar),
					)))
				})

				It("returns no warning for a version that has a schema", func() {
					Expect(create(newCluster(""))).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(noSchemaWarning)))
				})

				It("returns the fallback warning when the cluster allows the fallback", func() {
					Expect(create(withFallback(newCluster(devBuild)))).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(fallbackWarning)))
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(notValidatedWarning)))
				})

				It("admits a version with no lower schema to fall back to", func() {
					Expect(create(withDevParameter(withFallback(newCluster(epochWithoutSchema))))).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(
						"aerospike server version 99.0.0.0 " + notValidatedWarning)))
				})
			})
		})
	})

	Context("Update validation", func() {
		Context("spec.validationPolicy.allowConfigSchemaFallback", func() {
			Context("negative", func() {
				DescribeTable("rejects an update that ends on a version without its own schema with the fallback off",
					func(fromVersion string, fromFallback bool) {
						Expect(create(clusterOn(fromVersion, fromFallback))).To(Succeed())

						expectRejected(moveToWithFallback(minorWithoutSchema, false),
							unsupportedVersion(minorWithoutSchema))
					},
					Entry("an image update from a version that has a schema", "", false),
					Entry("turning the fallback off while staying on the version", minorWithoutSchema, true),
				)
			})

			Context("positive", func() {
				It("admits an image update that allows the fallback in the same update", func() {
					Expect(create(newCluster(""))).To(Succeed())

					Expect(moveToWithFallback(minorWithoutSchema, true)).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(
						"aerospike server version 8.2.99.0 " + noSchemaWarning)))
				})

				It("admits leaving the version and turning the fallback off in the same update", func() {
					Expect(create(withFallback(newCluster(minorWithoutSchema)))).To(Succeed())

					Expect(moveToWithFallback("", false)).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(noSchemaWarning)))
				})
			})
		})

		Context("ALLOW_UNVALIDATED_AEROSPIKE_VERSIONS (operator setting)", func() {
			BeforeEach(func() {
				allowUnvalidatedVersions("true")
			})

			Context("negative", func() {
				It("validates the config again on a move to a version with a schema", func() {
					Expect(create(withDevParameter(newCluster(devBuild)))).To(Succeed())

					expectRejected(moveTo(""), "aerospikeConfig not valid", devParameter)
				})

				// The setting has to stay on for as long as a cluster runs a version without a
				// schema: with it off the cluster cannot be updated, not even to leave that version.
				It("needs the setting on until the cluster has moved to a version with a schema", func() {
					Expect(create(newCluster(otherDevBuild))).To(Succeed())

					allowUnvalidatedVersions("false")

					expectRejected(moveTo(devBuild), unsupportedVersion(minorWithoutSchema))
					expectRejected(moveTo(""), "failed to start upgrade: unsupported aerospike version 8.3.99.0")

					allowUnvalidatedVersions("true")

					Expect(moveTo("")).To(Succeed())
				})
			})

			Context("positive", func() {
				It("admits a move from one version without a schema to another", func() {
					Expect(create(withDevParameter(newCluster(devBuild)))).To(Succeed())

					Expect(moveTo(otherDevBuild)).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(
						"aerospike server version 8.3.99.0 " + notValidatedWarning)))
				})

				It("admits a move from a version with a schema to one without", func() {
					Expect(create(newCluster(""))).To(Succeed())

					Expect(moveTo(devBuild)).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(notValidatedWarning)))
				})

				It("admits a move from a version without a schema to one with a schema", func() {
					Expect(create(newCluster(devBuild))).To(Succeed())

					Expect(moveTo("")).To(Succeed())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(noSchemaWarning)))
				})
			})
		})
	})
})
