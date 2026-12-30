package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

var _ = Describe("AerospikeCluster validation", func() {
	const (
		clusterName = "invalid-cluster"

		// Mount path used by the index-checkpoint cases that supply their own
		// backing volume, both as the namespace's index-checkpoint-path and as the
		// volume's aerospike.path.
		indexCheckpointPath = "/mnt/index-ckpt"

		// index-checkpoint-path under the default workdir volume, for cases that
		// exercise config-schema validation rather than volume backing.
		indexCheckpointWorkdirPath = "/opt/aerospike/index-ckpt"
	)

	ctx := context.TODO()

	// Create namespaced name for cluster
	clusterNamespacedName := uniqueNamespacedName(clusterName)

	// Another test cluster (dynamic object name for some cluster webhook test cases).
	var cName types.NamespacedName

	BeforeEach(func() {
		cName = types.NamespacedName{}
	})
	AfterEach(func() {
		// Delete the cluster after each test
		deleteCluster(ctx, clusterNamespacedName)

		if cName.Name != "" {
			deleteCluster(ctx, cName)
		}
	})

	Context("Deploy validation", func() {
		Context("spec.size", func() {
			Context("negative", func() {
				It("rejects zero size", func() {
					// Create AerospikeCluster with invalid size (0)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 0)

					// Deploy the cluster and expect an error due to invalid cluster size.
					err := envtests.K8sClient.Create(ctx, aeroCluster)

					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"spec.size: Invalid value: 0: spec.size in body should be greater than or equal to 1").
						Validate(err)
				})

				It("rejects negative size", func() {
					// Create AerospikeCluster with invalid size (-1)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, -1)
					aeroCluster.Spec.Size = -1

					// Deploy the cluster and expect an error due to invalid cluster size (negative integer).
					err := envtests.K8sClient.Create(ctx, aeroCluster)

					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							"spec.size in body should be greater than or equal to 1",
							"should be a non-negative integer",
						).
						Validate(err)
				})

				It("rejects size above 256", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 257)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							"AerospikeCluster.asdb.aerospike.com ",
							"spec.size: Invalid value: 257: spec.size in body should be less than or equal to 256").
						Validate(err)
				})
			})
		})

		Context("spec.image", func() {
			Context("negative", func() {
				It("rejects empty image", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.Image = "" // Empty image

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.CRDSchemaErrorPrefix,
							"spec.image: Invalid value: \"\": spec.image in body should be at least 1 chars long").
						Validate(err)
				})

				It("rejects invalid image format", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.Image = "aerospike/nosuchimage:latest@invalid-digest"

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"only Enterprise and Federal editions are allowed").
						Validate(err)
				})

				It("rejects image version below base (6.0.0.0)", func() {
					oldImage := testutil.GetEnterpriseImage("5.0.0.0")
					aeroCluster := testCluster.CreateAerospikeClusterPost640(clusterNamespacedName, 1, oldImage)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"image version 5.0.0.0 not supported. Base version 6.0.0.0").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig (mod-lua allow-unsafe-lua)", func() {
			setAllowUnsafeLua := func(imageVersion string) *asdbv1.AerospikeCluster {
				aeroCluster := testCluster.CreateAerospikeClusterPost640(
					clusterNamespacedName, 1, testutil.GetEnterpriseImage(imageVersion),
				)
				aeroCluster.Spec.AerospikeConfig.Value["mod-lua"] = map[string]interface{}{
					"allow-unsafe-lua": true,
				}

				return aeroCluster
			}

			DescribeTable("rejects builds that predate support",
				func(imageVersion, wantSubstr string) {
					err := envtests.K8sClient.Create(ctx, setAllowUnsafeLua(imageVersion))
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, wantSubstr).
						Validate(err)
				},
				Entry("8.0.0.16", "8.0.0.16",
					">= 8.0.0.17; image version 8.0.0.16 does not support it"),
				Entry("8.0.0.16 build suffix", "8.0.0.16-15_20261008T195914Z",
					">= 8.0.0.17; image version 8.0.0.16 does not support it"),
				Entry("7.2.0.18", "7.2.0.18",
					">= 7.2.0.19; image version 7.2.0.18 does not support it"),
				Entry("7.1.0.24", "7.1.0.24",
					">= 7.1.0.25; image version 7.1.0.24 does not support it"),
				Entry("8.1.2.1", "8.1.2.1",
					">= 8.1.2.2; image version 8.1.2.1 does not support it"),
			)

			DescribeTable("allows builds that include support",
				func(imageVersion string) {
					Expect(envtests.K8sClient.Create(ctx, setAllowUnsafeLua(imageVersion))).To(Succeed())
				},
				Entry("8.0.0.17", "8.0.0.17"),
				Entry("8.0.0.20 build suffix", "8.0.0.20-15_20261008T195914Z"),
				Entry("7.2.0.19", "7.2.0.19"),
				Entry("7.1.0.25", "7.1.0.25"),
				Entry("8.1.2.2", "8.1.2.2"),
			)
		})

		Context("spec.aerospikeConfig (default-ttl -1)", func() {
			withDefaultTTL := func(imageVersion string, nsTTL, setTTL int) *asdbv1.AerospikeCluster {
				aeroCluster := testCluster.CreateAerospikeClusterPost640(
					clusterNamespacedName, 1, testutil.GetEnterpriseImage(imageVersion),
				)
				ns := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
				ns["default-ttl"] = nsTTL
				ns["nsup-period"] = 60
				ns["sets"] = []interface{}{
					map[string]interface{}{"name": "s1", "default-ttl": setTTL},
				}

				return aeroCluster
			}

			DescribeTable("allows set default-ttl -1 (never expire)",
				func(imageVersion string) {
					Expect(envtests.K8sClient.Create(ctx, withDefaultTTL(imageVersion, 0, -1))).To(Succeed())
				},
				Entry("7.0.0.26", "7.0.0.26"),
				Entry("8.2.0.1", "8.2.0.1"),
				Entry("8.2.1.0", "8.2.1.0"),
			)

			DescribeTable("rejects values the server does not accept",
				func(nsTTL, setTTL int, wantSubstr string) {
					err := envtests.K8sClient.Create(ctx, withDefaultTTL("8.2.1.0", nsTTL, setTTL))
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, wantSubstr).
						Validate(err)
				},
				Entry("set default-ttl -2", 0, -2,
					"namespaces.0.sets.0.default-ttl Must be greater than or equal to -1"),
				Entry("namespace default-ttl -1", -1, 0,
					"namespaces.0.default-ttl Must be greater than or equal to 0"),
			)
		})

		Context("spec.storage", func() {
			Context("negative", func() {
				It("rejects when volumes are missing", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.Storage.Volumes = nil // Remove volumes

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"namespace storage device related devicePath /test/dev/xvdf not found in Storage config").
						Validate(err)
				})

				It("rejects when device is not in storage config", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					rawNs := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})

					namespaceConfig := rawNs[0].(map[string]interface{})
					if _, ok := namespaceConfig["storage-engine"].(map[string]interface{})["devices"]; ok {
						devList := namespaceConfig["storage-engine"].(map[string]interface{})["devices"].([]interface{})
						devList = append(
							devList, "andRandomDevice",
						)
						namespaceConfig["storage-engine"].(map[string]interface{})["devices"] = devList
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0] = namespaceConfig
						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						// Webhook response validation
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix,
								"namespace storage device related devicePath andRandomDevice not found in Storage config").
							Validate(err)
					}
				})
			})
		})

		Context("spec.aerospikeConfig (namespace)", func() {
			Context("negative", func() {
				It("rejects nil storage-engine", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					rawNs := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace]

					namespaces, ok := rawNs.([]interface{})
					if !ok || len(namespaces) == 0 {
						Fail("Namespace configuration is missing or not a slice")
					}

					namespaceConfig := namespaces[0].(map[string]interface{})
					namespaceConfig["storage-engine"] = nil
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0] = namespaceConfig
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"storage-engine is required namespaces").
						Validate(err)
				})

				It("rejects nil storage-engine.device", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					rawNs := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace]

					namespaces, ok := rawNs.([]interface{})
					if !ok || len(namespaces) == 0 {
						Fail("Namespace configuration is missing or not a slice")
					}

					namespaceConfig := namespaces[0].(map[string]interface{})
					if storageEngine, ok := namespaceConfig["storage-engine"].(map[string]interface{}); ok {
						// Force the invalid state
						storageEngine["devices"] = nil

						// Re-assign back up the chain to ensure the pointer/reference is updated
						namespaceConfig["storage-engine"] = storageEngine
					}

					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0] = namespaceConfig

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"aerospikeConfig not valid: generated config not valid for version",
							"config schema error",
							"{map[devices:<nil> type:device] number_one_of (root).",
							"namespaces.0.storage-engine Must validate one and only one schema (oneOf) namespaces.0.storage-engine}",
							"{<nil> invalid_type (root).namespaces.0.storage-engine.devices Invalid type.",
							"Expected: array, given: null namespaces.0.storage-engine.devices}").
						Validate(err)
				})

				It("rejects nil storage-engine.file", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)

					// Navigate the AerospikeConfig.Value structure
					config := aeroCluster.Spec.AerospikeConfig.Value
					if namespaces, ok := config[asdbv1.ConfKeyNamespace].([]interface{}); ok && len(namespaces) > 0 {
						ns := namespaces[0].(map[string]interface{})

						if storageEngine, ok := ns["storage-engine"].(map[string]interface{}); ok {
							// Force the invalid state
							storageEngine["files"] = nil

							// Re-assign back up the chain to ensure the pointer/reference is updated
							ns["storage-engine"] = storageEngine
							namespaces[0] = ns
							config[asdbv1.ConfKeyNamespace] = namespaces
						}
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							" aerospikeConfig not valid: generated config not valid for version",
							"config schema error [\t{map[devices:[/test/dev/xvdf] files:<nil> type:device]",
							"number_one_of (root).namespaces.0.storage-engine Must validate one and only one schema",
							"(oneOf) namespaces.0.storage-engine}\n \t{map[devices:[/test/dev/xvdf] files:<nil> type:device]",
							"number_one_of (root).namespaces.0.storage-engine Must validate one and only one schema",
							"(oneOf) namespaces.0.storage-engine}\n \t{<nil> invalid_type (root).namespaces.0.storage-engine.",
							"files Invalid type. Expected: array, given: null namespaces.0.storage-engine.files}\n]").
						Validate(err)
				})

				It("rejects 3 devices in single device string (shadow device config)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					rawNs := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})

					namespaceConfig := rawNs[0].(map[string]interface{})
					if _, ok :=
						namespaceConfig["storage-engine"].(map[string]interface{})["devices"]; ok {
						aeroCluster.Spec.Storage.Volumes = []asdbv1.VolumeSpec{
							{
								Name: "nsvol1",
								Source: asdbv1.VolumeSource{
									PersistentVolume: &asdbv1.PersistentVolumeSpec{
										Size:         resource.MustParse("1Gi"),
										StorageClass: testutil.StorageClass,
										VolumeMode:   v1.PersistentVolumeBlock,
									},
								},
								Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
									Path: "/dev/xvdf1",
								},
							},
							{
								Name: "nsvol2",
								Source: asdbv1.VolumeSource{
									PersistentVolume: &asdbv1.PersistentVolumeSpec{
										Size:         resource.MustParse("1Gi"),
										StorageClass: testutil.StorageClass,
										VolumeMode:   v1.PersistentVolumeBlock,
									},
								},
								Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
									Path: "/dev/xvdf2",
								},
							},
							{
								Name: "nsvol3",
								Source: asdbv1.VolumeSource{
									PersistentVolume: &asdbv1.PersistentVolumeSpec{
										Size:         resource.MustParse("1Gi"),
										StorageClass: testutil.StorageClass,
										VolumeMode:   v1.PersistentVolumeBlock,
									},
								},
								Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
									Path: "/dev/xvdf3",
								},
							},
						}

						namespaceConfig :=
							aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
						namespaceConfig["storage-engine"].(map[string]interface{})["devices"] =
							[]string{"/dev/xvdf1 /dev/xvdf2 /dev/xvdf3"}
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0] = namespaceConfig
						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						// Webhook response validation
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix,
								"invalid device name /dev/xvdf1 /dev/xvdf2 /dev/xvdf3.",
								"Max 2 device can be mentioned in single line (Shadow device config)").
							Validate(err)
					}
				})

				It("rejects device used in multiple namespaces", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					secondNs := map[string]interface{}{
						"name":               "ns1",
						"replication-factor": 2,
						"storage-engine": map[string]interface{}{
							"type":    "device",
							"devices": []interface{}{"/test/dev/xvdf"},
						},
					}

					nsList := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					nsList = append(nsList, secondNs)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = nsList
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"device /test/dev/xvdf is already being referenced in multiple namespaces (test, ns1)").
						Validate(err)
				})

				It("rejects when namespace configuration is missing", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					// Remove namespaces from AerospikeConfigSpec
					delete(aeroCluster.Spec.AerospikeConfig.Value, "namespaces")

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.MutatingClusterWebhookErrorPrefix,
							"aerospikeConfig.namespaces not present.").
						Validate(err)
				})

				It("rejects when namespace configuration is empty", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)

					// Set Namespace to nil
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = nil
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.MutatingClusterWebhookErrorPrefix,
							"aerospikeConfig.namespaces cannot be nil").
						Validate(err)
				})

				It("rejects when replication factor exceeds cluster size for SC", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1) // Size 1

					// 1. Get the namespaces slice from the Value map
					rawNamespaces := aeroCluster.Spec.AerospikeConfig.Value["namespaces"].([]interface{})

					// 2. Modify the first namespace's replication factor
					if len(rawNamespaces) > 0 {
						nsMap := rawNamespaces[0].(map[string]interface{})
						nsMap["replication-factor"] = 3
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"strong-consistency namespace replication-factor 3 cannot be more than cluster size 1").
						Validate(err)
				})

				It("rejects duplicate namespace names in aerospikeConfig.namespaces", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)

					nsList := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					// Append a second namespace entry with the same name as the first.
					firstNs := nsList[0].(map[string]interface{})
					dupNs := map[string]interface{}{
						"name":               firstNs["name"],
						"replication-factor": 2,
						"storage-engine": map[string]interface{}{
							"type": "memory",
						},
					}
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = append(nsList, dupNs)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							`duplicate name "test" in namespaces list section`).
						Validate(err)
				})

				It("rejects duplicate namespace names in aerospikeConfig.xdr.dcs namespaces", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)

					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyXdr] = map[string]interface{}{
						"dcs": []interface{}{
							map[string]interface{}{
								"name":               "dc1",
								"node-address-ports": []interface{}{"aeroclusterdst-0-0 3000"},
								"namespaces": []interface{}{
									map[string]interface{}{"name": "test"},
									map[string]interface{}{"name": "test"},
								},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							`xdr: duplicate name "test" in namespaces list section`).
						Validate(err)
				})

				It("rejects duplicate dc names in aerospikeConfig.xdr.dcs", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)

					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyXdr] = map[string]interface{}{
						"dcs": []interface{}{
							map[string]interface{}{
								"name":               "dc1",
								"node-address-ports": []interface{}{"aeroclusterdst-0-0 3000"},
								"namespaces": []interface{}{
									map[string]interface{}{"name": "test"},
								},
							},
							map[string]interface{}{
								"name":               "dc1",
								"node-address-ports": []interface{}{"aeroclusterdst-0-0 3000"},
								"namespaces": []interface{}{
									map[string]interface{}{"name": "test"},
								},
							},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							`xdr: duplicate name "dc1" in dcs list section`).
						Validate(err)
				})

				It("rejects AP namespace when persistence device is not in storage config", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceDeviceWithPath("test", 2, "/missing/dev/device0"),
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("\"vaerospikecluster.kb.io\"",
							"namespace storage device related devicePath /missing/dev/device0 not found in Storage config").
						Validate(err)
				})

				It("rejects AP in-memory namespace when persistence devices has invalid type", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceMemoryInvalidDevicesType("test", 2),
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							"\"vaerospikecluster.kb.io\"",
							"namespace storage devices must be a list, got string",
						).
						Validate(err)
				})
				// Bug: Add meaningful response message string for non-string entry
				// instead of null namespaces.0.storage-engine.files.
				It("rejects AP in-memory namespace when persistence files contains non-string entry", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceMemoryBadFileTypes("test", 2),
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							"\"vaerospikecluster.kb.io\"",
							"aerospikeConfig not valid: generated config not valid for version",
							" invalid_type (root).namespaces.0.storage-engine.files Invalid type",
							"Expected: array, given: null namespaces.0.storage-engine.files",
						).
						Validate(err)
				})
			})
			Context("positive", func() {
				It("allows AP in-memory namespace without persistent files or devices", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceMemoryDataSizeOnly("test", 2),
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})
		})

		Context("spec.aerospikeConfig (index-type and sindex-type mounts)", func() {
			Context("negative", func() {
				DescribeTable("rejects index mounts not backed by spec.storage",
					func(indexKey string, mounts []interface{}, msgSubs ...string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
							apNamespaceDeviceWithIndexMounts("test", 2, indexKey, mounts),
						}

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(append([]string{testutil.WebhookErrorPrefix}, msgSubs...)...).
							Validate(err)
					},
					Entry("index-type mount not in storage", asdbv1.ConfKeyIndexType,
						[]interface{}{"/mnt/index"},
						"namespace index-type mount /mnt/index not found in Storage config"),
					Entry("sindex-type mount not in storage", asdbv1.ConfKeySindexType,
						[]interface{}{"/mnt/sindex"},
						"namespace sindex-type mount /mnt/sindex not found in Storage config"),
					Entry("sindex-type with empty mounts", asdbv1.ConfKeySindexType,
						[]interface{}{},
						"no mounts for namespace sindex-type"),
				)
			})

			Context("positive", func() {
				It("allows sindex-type mount backed by a Filesystem volume", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceDeviceWithIndexMounts("test", 2, asdbv1.ConfKeySindexType,
							[]interface{}{"/opt/aerospike"}),
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows sindex-type shmem without mounts", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					ns := apNamespaceMemoryDataSizeOnly("test", 2)
					ns[asdbv1.ConfKeySindexType] = map[string]interface{}{"type": "shmem"}
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{ns}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})
		})

		Context("spec.previewFeatures (backup-restore)", func() {
			Context("positive", func() {
				It("accepts backup-restore with its config keys", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.BackupRestoreServerVersion),
					)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureBackupRestore}
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyServiceMaxBackupThreads] = 64
					serviceConf[asdbv1.ConfKeyServiceMaxRestoreThreads] = 64

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})

			Context("negative", func() {
				It("rejects backup-restore config keys without previewFeatures opt-in", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.BackupRestoreServerVersion),
					)
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					serviceConf[asdbv1.ConfKeyServiceMaxRestoreThreads] = 64

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"max-restore-threads", "not listed in spec.previewFeatures").
						Validate(err)
				})

				It("rejects backup-restore with a server version that does not have it", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureBackupRestore}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"preview feature", "requires server version").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig (index-checkpoint)", func() {
			Context("negative", func() {
				It("rejects index-checkpoint-path with server version < "+testutil.IndexCheckpointPreviewServerVersion, func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.CgroupMemTrackingServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"preview feature", "requires server version").
						Validate(err)
				})

				It("rejects index-checkpoint-threads out of range [1,16]", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointPath)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeyIndexCheckpointThreads] = 0 // below minimum of 1
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"aerospikeConfig not valid: generated config not valid for version").
						Validate(err)
				})

				It("rejects service index-checkpoint-path without previewFeatures opt-in", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint-path", "not listed in spec.previewFeatures").
						Validate(err)
				})

				It("rejects index-checkpoint in previewFeatures with server version >= "+
					testutil.IndexCheckpointGAServerVersion, func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointGAServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint", "is not a preview feature", "remove it from spec.previewFeatures").
						Validate(err)
				})

				It("rejects index-checkpoint in previewFeatures with server version >= "+
					testutil.IndexCheckpointGAServerVersion+" even with no index-checkpoint config", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointGAServerVersion),
					)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint", "is not a preview feature", "remove it from spec.previewFeatures").
						Validate(err)
				})

				DescribeTable("rejects a namespace index-checkpoint key without previewFeatures opt-in",
					func(key string, value interface{}) {
						aeroCluster := testCluster.CreateAerospikeClusterPost640(
							clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
						)
						firstNamespace :=
							aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
						firstNamespace[key] = value

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix,
								key, "not listed in spec.previewFeatures").
							Validate(err)
					},
					Entry("skip-checkpoint", asdbv1.ConfKeySkipCheckpoint, true),
					Entry("index-checkpoint-threads", asdbv1.ConfKeyIndexCheckpointThreads, 8),
					Entry("index-checkpoint-compression", asdbv1.ConfKeyIndexCheckpointCompression, false),
				)

				It("rejects unknown preview feature name", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.PreviewFeatures = []string{"nonexistent-feature"}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "unknown preview feature").
						Validate(err)
					Expect(err.Error()).NotTo(ContainSubstring(asdbv1.AllowUnvalidatedVersionsEnvVar))
				})

				// The operator passes an unknown name through only for a server version it
				// has no config schema for, and only when it allows unvalidated versions.
				Context("with a preview feature the operator does not know", func() {
					// Dev builds of versions the operator has no config schema for: one new
					// enough for index-checkpoint and one too old for it.
					const (
						versionWithoutSchema    = "8.2.99.0-17-gcac8d417d"
						oldVersionWithoutSchema = "8.1.99.0-17-gcac8d417d"
					)

					newCluster := func(version string, previewFeatures ...string) *asdbv1.AerospikeCluster {
						aeroCluster := testCluster.CreateAerospikeClusterPost640(
							clusterNamespacedName, 1, testutil.GetEnterpriseImage(version),
						)
						aeroCluster.Spec.PreviewFeatures = previewFeatures

						return aeroCluster
					}

					It("names the fallback field and the operator setting on a cluster that falls back", func() {
						aeroCluster := newCluster(versionWithoutSchema, "nonexistent-feature")
						aeroCluster.Spec.ValidationPolicy = &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: true}

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix,
								"unknown preview feature",
								configschema.FallbackField,
								asdbv1.AllowUnvalidatedVersionsEnvVar+"=true").
							Validate(err)
					})

					Context("when the operator allows unvalidated server versions", func() {
						BeforeEach(func() {
							GinkgoT().Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "true")
							envtests.GlobalWarnings.Reset()
						})

						It("allows unknown preview feature on a version without a schema, with a warning", func() {
							aeroCluster := newCluster(versionWithoutSchema, "nonexistent-feature")

							Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).To(Succeed())
							Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(
								`preview feature "nonexistent-feature" is not known to this operator`)))
						})

						// The fallback wins over running without a schema, for the config and
						// for the preview names alike.
						It("rejects the unknown feature on a cluster that uses the config schema fallback", func() {
							aeroCluster := newCluster(versionWithoutSchema, "nonexistent-feature")
							aeroCluster.Spec.ValidationPolicy = &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: true}

							err := envtests.K8sClient.Create(ctx, aeroCluster)
							Expect(err).To(HaveOccurred())

							envtests.NewStatusErrorMatcher().
								WithMessageSubstrings(testutil.WebhookErrorPrefix,
									"unknown preview feature", configschema.FallbackField).
								Validate(err)
						})

						// The operator singles out no name, not even the server's yaml-config,
						// which it cannot run with: on such a version the user decides.
						It("allows the server's yaml-config like any other name it does not know", func() {
							aeroCluster := newCluster(versionWithoutSchema, "yaml-config")

							Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).To(Succeed())
							Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(
								`preview feature "yaml-config" is not known to this operator`)))
						})

						// For a version the operator has a schema for, the setting changes nothing.
						It("rejects the name on a version that has a schema", func() {
							err := envtests.K8sClient.Create(ctx, newCluster("", "nonexistent-feature"))
							Expect(err).To(HaveOccurred())

							envtests.NewStatusErrorMatcher().
								WithMessageSubstrings(testutil.WebhookErrorPrefix, "unknown preview feature").
								Validate(err)
						})

						It("still checks the server version of a preview feature it knows", func() {
							err := envtests.K8sClient.Create(ctx, newCluster(
								oldVersionWithoutSchema, asdbv1.PreviewFeatureIndexCheckpoint, "nonexistent-feature",
							))
							Expect(err).To(HaveOccurred())

							envtests.NewStatusErrorMatcher().
								WithMessageSubstrings(testutil.WebhookErrorPrefix,
									`preview feature "index-checkpoint" requires server version >= `+
										testutil.IndexCheckpointPreviewServerVersion).
								Validate(err)
						})
					})
				})

				It("rejects index-checkpoint-path backed by an emptyDir volume", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)

					svc := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					svc[asdbv1.ConfKeyServiceIndexCheckpointPath] = indexCheckpointPath
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
						Name: "index-ckpt",
						Source: asdbv1.VolumeSource{
							EmptyDir: &v1.EmptyDirVolumeSource{},
						},
						Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
							Path: indexCheckpointPath,
						},
					})

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint-path", "\"/mnt/index-ckpt\"", "\"index-ckpt\"", "not a persistentVolumeClaim").
						Validate(err)
				})

				It("rejects index-checkpoint-path backed by a hostPath volume", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					svc := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					svc[asdbv1.ConfKeyServiceIndexCheckpointPath] = indexCheckpointPath
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
						Name: "index-ckpt",
						Source: asdbv1.VolumeSource{
							HostPath: &v1.HostPathVolumeSource{Path: indexCheckpointPath},
						},
						Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
							Path: indexCheckpointPath,
							AttachmentOptions: asdbv1.AttachmentOptions{
								MountOptions: asdbv1.MountOptions{ReadOnly: ptr.To(true)},
							},
						},
					})

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint-path", "\"index-ckpt\"", "not a persistentVolumeClaim").
						Validate(err)
				})

				It("rejects index-checkpoint-path backed by a Block-mode PersistentVolume", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					svc := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					svc[asdbv1.ConfKeyServiceIndexCheckpointPath] = indexCheckpointPath
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
						Name: "index-ckpt",
						Source: asdbv1.VolumeSource{
							PersistentVolume: &asdbv1.PersistentVolumeSpec{
								Size:         resource.MustParse("1Gi"),
								StorageClass: testutil.StorageClass,
								VolumeMode:   v1.PersistentVolumeBlock,
							},
						},
						Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
							Path: indexCheckpointPath,
						},
					})

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint-path", "\"index-ckpt\"", "volumeMode Block", "Filesystem-mode").
						Validate(err)
				})

				It("rejects index-checkpoint-path with no backing storage volume", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					svc := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
					svc[asdbv1.ConfKeyServiceIndexCheckpointPath] = indexCheckpointPath
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint-path", "not backed by any storage volume").
						Validate(err)
				})

				// The name guard mirrors the server's rule: with the global path set, a
				// namespace named like the checkpoint directory layout's siblings crashes
				// asd at startup — so admission must reject it first.
				DescribeTable("rejects a namespace name that collides with the checkpoint directory layout",
					func(nsName string) {
						aeroCluster := testCluster.CreateAerospikeClusterPost640(
							clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
						)
						setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
						aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
						addInMemoryNamespace(aeroCluster, nsName, nil)

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix,
								nsName, "unusable with service index-checkpoint-path").
							Validate(err)
					},
					Entry(".tmp suffix (the save's staging dir)", "cache.tmp"),
					Entry(".deleting suffix (an interrupted go-live delete)", "cache.deleting"),
				)

				It("rejects a colliding namespace name even with skip-checkpoint set", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					addInMemoryNamespace(aeroCluster, "cache.tmp", map[string]interface{}{
						asdbv1.ConfKeySkipCheckpoint: true,
					})

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"cache.tmp", "unusable with service index-checkpoint-path").
						Validate(err)
				})
			})

			Context("positive", func() {
				BeforeEach(func() {
					envtests.GlobalWarnings.Reset()
				})

				It("allows index-checkpoint-path and index-checkpoint-threads for version >= "+
					testutil.IndexCheckpointPreviewServerVersion, func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeyIndexCheckpointThreads] = 4
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows index-checkpoint config keys without previewFeatures opt-in for version >= "+
					testutil.IndexCheckpointGAServerVersion, func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointGAServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeyIndexCheckpointThreads] = 4
					firstNamespace[asdbv1.ConfKeyIndexCheckpointCompression] = false
					firstNamespace[asdbv1.ConfKeySkipCheckpoint] = false

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows index-checkpoint-compression for version >= "+
					testutil.IndexCheckpointPreviewServerVersion, func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeyIndexCheckpointCompression] = false
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows skip-checkpoint on a namespace", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeySkipCheckpoint] = true
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows skip-checkpoint without any index-checkpoint-path", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeySkipCheckpoint] = false
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows index-checkpoint-threads at the server's default of 16", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					firstNamespace :=
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})[0].(map[string]interface{})
					firstNamespace[asdbv1.ConfKeyIndexCheckpointThreads] = 16
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows a colliding namespace name when index-checkpoint-path is unset", func() {
					// The guard is scoped to the feature being on — it is not a new
					// cluster-wide namespace-naming rule.
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					addInMemoryNamespace(aeroCluster, "cache.tmp", nil)

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})
		})

		Context("spec.aerospikeConfig (SC in-memory namespaces)", func() {
			Context("negative", func() {
				It("rejects pure in-memory SC namespace without index-checkpoint-path", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					addSCInMemoryNamespace(aeroCluster, "sc-mem")

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"sc-mem", "pure in-memory SC namespace",
							"either enable checkpointing").
						Validate(err)
				})

				It("rejects skip-checkpoint on a pure in-memory SC namespace", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					addSCInMemoryNamespace(aeroCluster, "sc-mem", map[string]interface{}{
						asdbv1.ConfKeySkipCheckpoint: true,
					})

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"sc-mem", "pure in-memory SC namespace",
							"skip-checkpoint cannot be set").
						Validate(err)
				})

				It("rejects adding skip-checkpoint to a pure in-memory SC namespace on update", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					addSCInMemoryNamespace(aeroCluster, "sc-mem")
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					nsList := current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					for _, nsIface := range nsList {
						ns := nsIface.(map[string]interface{})
						if ns[asdbv1.ConfKeyName] == "sc-mem" {
							ns[asdbv1.ConfKeySkipCheckpoint] = true
							break
						}
					}

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"sc-mem", "pure in-memory SC namespace",
							"skip-checkpoint cannot be set").
						Validate(err)
				})
			})

			Context("positive", func() {
				It("allows pure in-memory SC namespace when index-checkpoint-path is configured", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					addSCInMemoryNamespace(aeroCluster, "sc-mem")

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows device-backed in-memory SC namespace with skip-checkpoint and no checkpoint path", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					// Use a distinct device path — /test/dev/xvdf is already claimed by the "test" namespace.
					addSCInMemoryDeviceBackedNamespace(aeroCluster, "sc-mem-dev", "/test/dev/xvdg",
						map[string]interface{}{
							asdbv1.ConfKeySkipCheckpoint: true,
						})

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows all-device-backed SC in-memory with checkpointing disabled entirely", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					// No previewFeatures, no index-checkpoint-path — device-backed in-memory doesn't need it.
					// Use a distinct device path — /test/dev/xvdf is already claimed by the "test" namespace.
					addSCInMemoryDeviceBackedNamespace(aeroCluster, "sc-mem-dev", "/test/dev/xvdg", nil)

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})
		})

		Context("spec.aerospikeConfig", func() {
			Context("negative", func() {
				It("rejects empty aerospikeConfig", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.AerospikeConfig = &asdbv1.AerospikeConfigSpec{}
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(" ",
							testutil.MutatingClusterWebhookErrorPrefix,
							"spec.aerospikeConfig cannot be nil").
						Validate(err)
				})

				It("rejects invalid aerospikeConfig", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.AerospikeConfig = &asdbv1.AerospikeConfigSpec{
						Value: map[string]interface{}{
							asdbv1.ConfKeyNamespace: "invalidConf",
						},
					}
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(" ",
							testutil.MutatingClusterWebhookErrorPrefix,
							"aerospikeConfig.namespaces not valid namespace list invalidConf").
						Validate(err)
				})

				It("rejects using syslog param with file or console logging", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					loggingConf := []interface{}{
						map[string]interface{}{
							"name":     "anyFileName",
							"path":     "/dev/log",
							"tag":      "asd",
							"facility": "local0",
						},
					}
					aeroCluster.Spec.AerospikeConfig.Value["logging"] = loggingConf

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"can use facility only with `syslog` in aerospikeConfig.logging",
							"map[facility:local0 name:anyFileName path:/dev/log tag:asd]").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig (service)", func() {
			BeforeEach(func() {
				envtests.GlobalWarnings.Reset()
			})

			Context("positive", func() {
				It("allows setting advertise-ipv6", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})["advertise-ipv6"] = true
					setInitImageTag(aeroCluster, ipv6InitImageTag)

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("allows identical advertise-ipv6 rack overrides", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.RackConfig.Racks = testCluster.GetDummyRackConf(1, 2)

					for idx := range aeroCluster.Spec.RackConfig.Racks {
						aeroCluster.Spec.RackConfig.Racks[idx].InputAerospikeConfig = advertiseIPv6RackConfig()
					}

					setInitImageTag(aeroCluster, ipv6InitImageTag)

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})

			Context("negative", func() {
				It("rejects advertise-ipv6 differing across racks", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.RackConfig.Racks = testCluster.GetDummyRackConf(1, 2)
					aeroCluster.Spec.RackConfig.Racks[0].InputAerospikeConfig = advertiseIPv6RackConfig()
					setInitImageTag(aeroCluster, ipv6InitImageTag)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"advertise-ipv6 value should be same across all racks").
						Validate(err)
				})

				It("rejects advertise-ipv6 with init container older than 2.6.0", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})["advertise-ipv6"] = true
					setInitImageTag(aeroCluster, "aerospike-kubernetes-init:2.5.4")

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"cannot use advertise-ipv6, init container version 2.5.4 is less than 2.6.0").
						Validate(err)
				})

				It("rejects setting node-id", func() {
					// Service conf: "node-id"
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})["node-id"] = "a1"

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.MutatingClusterWebhookErrorPrefix,
							"failed to set default aerospikeConfig.service config:",
							"config node-id can not have non-default value (string a1).",
							"It will be set internally (string ENV_NODE_ID)").
						Validate(err)
				})

				It("rejects setting cluster-name", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					// 1. Extract the service configuration map
					serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})

					// 2. Assign the value to the specific key
					serviceConf[testutil.ClusterNameConfig] = testutil.ClusterNameConfig

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.MutatingClusterWebhookErrorPrefix,
							"failed to set default aerospikeConfig.service config:",
							"config cluster-name can not have non-default value (string cluster-name).",
							fmt.Sprintf("It will be set internally (string %s)", clusterNamespacedName.Name)).
						Validate(err)
				})

				It("rejects feature-key-file path not in storage volumes", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService] = map[string]interface{}{
						"feature-key-file": "/randompath/features.conf",
					}
					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"feature-key-file paths or tls paths or default-password-file path or "+
								"xdr.dcs auth-password-file path are not mounted",
							"- create an entry for '/randompath/features.conf' in 'storage.volumes'").
						Validate(err)
				})

				It("warns when cgroup-mem-tracking is absent (version >= "+testutil.CgroupMemTrackingServerVersion+")", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.CgroupMemTrackingServerVersion),
					)

					Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})

				It("warns when cgroup-mem-tracking is false (version >= "+testutil.CgroupMemTrackingServerVersion+")", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.CgroupMemTrackingServerVersion),
					)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface {
					})[asdbv1.ConfigKeyCgroupMemTracking] = false

					Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})
			})
			Context("positive", func() {
				It("does not warn when cgroup-mem-tracking is true "+
					"(version >= "+testutil.CgroupMemTrackingServerVersion+")", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.CgroupMemTrackingServerVersion),
					)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface {
					})[asdbv1.ConfigKeyCgroupMemTracking] = true

					Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})

				It("does not warn when cgroup-mem-tracking is absent "+
					"(version < "+testutil.CgroupMemTrackingServerVersion+")", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.Pre810ServerVersion),
					)

					Expect(envtests.WarningK8sClient.Create(ctx, aeroCluster)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})
			})
		})

		Context("spec.aerospikeConfig (network)", func() {
			Context("negative", func() {
				It("rejects non-default access-addresses on network.service", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					networkConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
					serviceConf := networkConf[asdbv1.ConfKeyNetworkService].(map[string]interface{})
					serviceConf["access-addresses"] = []string{"<access_addresses>"}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.MutatingClusterWebhookErrorPrefix,
							"failed to set default aerospikeConfig.network.service config:",
							"access-addresses",
							"can not have non-default value",
						).
						Validate(err)
				})

				It("rejects non-default tls-access-addresses on network.service when TLS is enabled", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					networkConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
					serviceConf := networkConf[asdbv1.ConfKeyNetworkService].(map[string]interface{})
					serviceConf["tls-access-addresses"] = []string{"<tls-access-addresses>"}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.MutatingClusterWebhookErrorPrefix,
							"failed to set default aerospikeConfig.network.service config:",
							"tls-access-addresses",
							"can not have non-default value",
						).
						Validate(err)
				})

				It("rejects TLS config when cert-file is set without key-file", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					networkConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
					networkConf["tls"] = []interface{}{
						map[string]interface{}{
							"name":      "aerospike-a-0.test-runner",
							"cert-file": "/randompath/svc_cluster_chain.pem",
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("\"vaerospikecluster.kb.io\"",
							"both `cert-file` and `key-file` must be set together in tlsConf map",
						).
						Validate(err)
				})

				It("rejects both ca-file and ca-path in network.tls", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					networkConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
					networkConf["tls"] = []interface{}{
						map[string]interface{}{
							"name":      "aerospike-a-0.test-runner",
							"cert-file": "/etc/aerospike/secret/svc_cluster_chain.pem",
							"key-file":  "/etc/aerospike/secret/svc_key.pem",
							"ca-file":   "/etc/aerospike/secret/cacert.pem",
							"ca-path":   "/etc/aerospike/secret/cacerts",
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("\"vaerospikecluster.kb.io\"",
							"both `ca-path` and `ca-file` cannot be set in `tls`",
						).
						Validate(err)
				})

				It("rejects ca-file path pointing to Secret Manager", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					networkConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
					networkConf["tls"] = []interface{}{
						map[string]interface{}{
							"name":      "aerospike-a-0.test-runner",
							"cert-file": "/etc/aerospike/secret/svc_cluster_chain.pem",
							"key-file":  "/etc/aerospike/secret/svc_key.pem",
							"ca-file":   "secrets:Test-secret:Key",
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("\"vaerospikecluster.kb.io\"",
							"feature-key-file paths or tls paths or default-password-file path or "+
								"xdr.dcs auth-password-file path are not mounted",
							"secrets:Test-secret:Key",
						).
						Validate(err)
				})

				It("rejects ca-path pointing to Secret Manager", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					networkConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork].(map[string]interface{})
					networkConf["tls"] = []interface{}{
						map[string]interface{}{
							"name":      "aerospike-a-0.test-runner",
							"cert-file": "/etc/aerospike/secret/svc_cluster_chain.pem",
							"key-file":  "/etc/aerospike/secret/svc_key.pem",
							"ca-path":   "secrets:Test-secret:Key",
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("\"vaerospikecluster.kb.io\"",
							"feature-key-file paths or tls paths or default-password-file path or "+
								"xdr.dcs auth-password-file path are not mounted",
							"secrets:Test-secret:Key",
						).
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig (xdr)", func() {
			Context("negative", func() {
				DescribeTable("rejects invalid xdr.dcs auth/tls configuration",
					func(extra map[string]interface{}, msgSubs ...string) {
						aeroCluster := testCluster.CreateAerospikeClusterPost640(
							clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
						)
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyXdr] = map[string]interface{}{
							"dcs": []interface{}{xdrDC(extra)},
						}

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						envtests.NewStatusErrorMatcher().WithMessageSubstrings(msgSubs...).Validate(err)
					},
					Entry("tls-name not defined in network.tls",
						map[string]interface{}{"tls-name": "unknown-tls"},
						testutil.WebhookErrorPrefix, "must refer the TLS configuration defined in network.tls"),
					Entry("connector dc with non-none auth-mode",
						map[string]interface{}{"connector": true, "auth-mode": "internal"},
						testutil.WebhookErrorPrefix, "auth-mode must be 'none' or omitted for 'connector' datacenters"),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("connector dc with auth-password-file set",
						map[string]interface{}{
							"connector": true, "auth-password-file": "/etc/aerospike/secret/password.txt",
						},
						testutil.WebhookErrorPrefix, "auth-password-file is not allowed for 'connector' datacenters"),
					Entry("connector dc with auth-user set",
						map[string]interface{}{"connector": true, "auth-user": "admin"},
						testutil.WebhookErrorPrefix, "auth-user is not allowed for 'connector' datacenters"),
					Entry("auth-user set with auth-mode none",
						map[string]interface{}{"auth-mode": "none", "auth-user": "admin"},
						testutil.WebhookErrorPrefix, "auth-mode must not be 'none' when auth-user is set"),
					Entry("credentialed auth-mode without auth-user",
						map[string]interface{}{"auth-mode": "internal"},
						testutil.WebhookErrorPrefix, "auth-user is required when auth-mode is 'internal'"),
					Entry("auth-user without auth-password-file",
						map[string]interface{}{"auth-mode": "internal", "auth-user": "admin"},
						testutil.WebhookErrorPrefix, "auth-user is set but auth-password-file is missing"),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("auth-password-file without auth-user",
						map[string]interface{}{"auth-password-file": "/etc/aerospike/secret/password.txt"},
						testutil.WebhookErrorPrefix, "auth-password-file is set but auth-user is missing"),
					Entry("auth-mode pki without tls-name",
						map[string]interface{}{"auth-mode": "pki"},
						testutil.WebhookErrorPrefix, "tls-name is required when auth-mode is 'pki'"),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("auth-mode external without tls-name",
						map[string]interface{}{
							"auth-mode": "external", "auth-user": "admin",
							"auth-password-file": "/etc/aerospike/secret/password.txt",
						},
						testutil.WebhookErrorPrefix, "tls-name is required when auth-mode is 'external'"),
				)

				It("rejects xdr.dcs auth-password-file path not in storage volumes", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyXdr] = map[string]interface{}{
						"dcs": []interface{}{xdrDC(map[string]interface{}{
							"auth-mode": "internal", "auth-user": "admin",
							"auth-password-file": "/randompath/password.txt",
						})},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"feature-key-file paths or tls paths or default-password-file path or "+
								"xdr.dcs auth-password-file path are not mounted",
							"- create an entry for '/randompath/password.txt' in 'storage.volumes'").
						Validate(err)
				})
			})

			Context("positive", func() {
				DescribeTable("allows valid xdr.dcs auth/tls configurations",
					func(extra map[string]interface{}) {
						aeroCluster := testCluster.CreateAerospikeClusterPost640(
							clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
						)
						aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyXdr] = map[string]interface{}{
							"dcs": []interface{}{xdrDC(extra)},
						}

						Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
					},
					Entry("no auth/tls fields set (defaults)", map[string]interface{}{}),
					Entry("tls-name referencing a configured network.tls entry",
						map[string]interface{}{"tls-name": "aerospike-a-0.test-runner"}),
					Entry("connector dc without auth fields",
						map[string]interface{}{"connector": true}),
					Entry("connector dc with auth-mode explicitly none",
						map[string]interface{}{"connector": true, "auth-mode": "none"}),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("auth-mode internal with matching auth-user/auth-password-file",
						map[string]interface{}{
							"auth-mode": "internal", "auth-user": "admin",
							"auth-password-file": "/etc/aerospike/secret/password.txt",
						}),
					Entry("auth-mode pki with tls-name but no auth-user",
						map[string]interface{}{"auth-mode": "pki", "tls-name": "aerospike-a-0.test-runner"}),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("auth-mode external with auth-user/auth-password-file/tls-name",
						map[string]interface{}{
							"auth-mode": "external", "auth-user": "admin",
							"auth-password-file": "/etc/aerospike/secret/password.txt",
							"tls-name":           "aerospike-a-0.test-runner",
						}),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("auth-mode external-insecure with auth-user/auth-password-file but no tls-name",
						map[string]interface{}{
							"auth-mode": "external-insecure", "auth-user": "admin",
							"auth-password-file": "/etc/aerospike/secret/password.txt",
						}),
					//nolint:gosec // G101 test config path, not real credentials
					Entry("auth-mode internal with vault-prefixed auth-password-file (mount not required)",
						map[string]interface{}{
							"auth-mode": "internal", "auth-user": "admin",
							"auth-password-file": "vault:auth-password",
						}),

					Entry("auth-mode internal with secrets-prefixed auth-password-file (mount not required)",
						map[string]interface{}{
							"auth-mode": "internal", "auth-user": "admin",
							"auth-password-file": "secrets:AerospikeSecrets:AuthPassword",
						}),
				)

				It("allows xdr.dcs auth-password-file path mounted via storage volumes", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyXdr] = map[string]interface{}{
						"dcs": []interface{}{xdrDC(map[string]interface{}{
							"auth-mode": "internal", "auth-user": "admin",
							"auth-password-file": "/randompath/password.txt",
						})},
					}
					aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
						Name: "xdr-auth-password",
						Source: asdbv1.VolumeSource{
							PersistentVolume: &asdbv1.PersistentVolumeSpec{
								Size:         resource.MustParse("1Gi"),
								StorageClass: testutil.StorageClass,
								VolumeMode:   v1.PersistentVolumeFilesystem,
							},
						},
						Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
							Path: "/randompath",
						},
					})

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})
			})
		})

		Context("spec.operations", func() {
			Context("negative", func() {
				It("rejects invalid operation kind (Enum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.Operations = []asdbv1.OperationSpec{
						{Kind: asdbv1.OperationKind("NotAValidKind"), ID: "x"},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "spec.operations", "kind").
						Validate(err)
				})

				It("rejects empty operation id (MinLength=1)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.Operations = []asdbv1.OperationSpec{
						{Kind: asdbv1.OperationWarmRestart, ID: ""},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "spec.operations", "id").
						Validate(err)
				})

				It("rejects operation id longer than 20 characters (MaxLength=20)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.Operations = []asdbv1.OperationSpec{
						{Kind: asdbv1.OperationWarmRestart, ID: strings.Repeat("a", 21)},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "spec.operations", "id").
						Validate(err)
				})
			})
		})

		Context("spec.podSpec", func() {
			Context("negative", func() {
				It("rejects dnsPolicy Default", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					defaultDNS := v1.DNSDefault
					aeroCluster.Spec.PodSpec.InputDNSPolicy = &defaultDNS

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"dnsPolicy: Default is not supported").
						Validate(err)
				})

				It("rejects dnsPolicy None without dnsConfig", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					noneDNS := v1.DNSNone
					aeroCluster.Spec.PodSpec.InputDNSPolicy = &noneDNS

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"dnsConfig is required field when dnsPolicy is set to None").
						Validate(err)
				})

				It("rejects hostNetwork and MultiPodPerHost both enabled", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.PodSpec.HostNetwork = true
					aeroCluster.Spec.PodSpec.MultiPodPerHost = ptr.To(true)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"host networking cannot be enabled with multi pod per host").
						Validate(err)
				})
			})

			Context("positive", func() {
				It("allows dnsPolicy ClusterFirst when set explicitly", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					cf := v1.DNSClusterFirst
					aeroCluster.Spec.PodSpec.InputDNSPolicy = &cf

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(fetched.Spec.PodSpec.DNSPolicy).To(Equal(v1.DNSClusterFirst))
				})

				It("allows dnsPolicy None when dnsConfig is set", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					noneDNS := v1.DNSNone
					aeroCluster.Spec.PodSpec.InputDNSPolicy = &noneDNS
					aeroCluster.Spec.PodSpec.DNSConfig = &v1.PodDNSConfig{
						Nameservers: []string{"8.8.8.8"},
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(fetched.Spec.PodSpec.DNSPolicy).To(Equal(v1.DNSNone))
					Expect(fetched.Spec.PodSpec.DNSConfig).ToNot(BeNil())
					Expect(fetched.Spec.PodSpec.DNSConfig.Nameservers).To(Equal([]string{"8.8.8.8"}))
				})
			})
		})

		Context("spec.seedsFinderServices.loadBalancer", func() {
			Context("negative", func() {
				It("rejects loadBalancer port below 1024 (Minimum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.SeedsFinderServices = asdbv1.SeedsFinderServices{
						LoadBalancer: &asdbv1.LoadBalancerSpec{
							Port: 1023,
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "port").
						Validate(err)
				})

				It("rejects loadBalancer targetPort above 65535 (Maximum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.SeedsFinderServices = asdbv1.SeedsFinderServices{
						LoadBalancer: &asdbv1.LoadBalancerSpec{
							TargetPort: 65536,
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "targetPort").
						Validate(err)
				})

				It("rejects invalid externalTrafficPolicy (Enum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					bad := v1.ServiceExternalTrafficPolicy("NotLocalOrCluster")
					aeroCluster.Spec.SeedsFinderServices = asdbv1.SeedsFinderServices{
						LoadBalancer: &asdbv1.LoadBalancerSpec{
							ExternalTrafficPolicy: bad,
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "externalTrafficPolicy").
						Validate(err)
				})
			})
		})

		Context("spec.operatorClientCertSpec", func() {
			Context("negative", func() {
				It("rejects both SecretCertSource and CertPathInOperator set", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.OperatorClientCertSpec.CertPathInOperator = &asdbv1.AerospikeCertPathInOperatorSource{}

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"either `secretCertSource` or `certPathInOperator` must be set in `operatorClientCertSpec` but not both").
						Validate(err)
				})

				It("rejects missing ClientKeyFilename", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.OperatorClientCertSpec.SecretCertSource.ClientKeyFilename = ""

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"both `clientCertFilename` and `clientKeyFilename` should be either set or not set in `secretCertSource`").
						Validate(err)
				})

				It("rejects both CaCertsFilename and CaCertsSource set", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.OperatorClientCertSpec.SecretCertSource.CaCertsSource = &asdbv1.CaCertsSource{}

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"both `caCertsFilename` or `caCertsSource` cannot be set in `secretCertSource`").
						Validate(err)
				})

				It("rejects missing clientCertPath", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.OperatorClientCertSpec.SecretCertSource = nil
					aeroCluster.Spec.OperatorClientCertSpec.CertPathInOperator =
						&asdbv1.AerospikeCertPathInOperatorSource{
							CaCertsPath:    "cacert.pem",
							ClientKeyPath:  "svc_key.pem",
							ClientCertPath: "",
						}

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"both `clientCertPath` and `clientKeyPath` should be either set or not set in `certPathInOperator`").
						Validate(err)
				})

				It("rejects when operator client cert is not configured", func() {
					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						clusterNamespacedName, 1, testutil.LatestEnterpriseImage,
					)
					aeroCluster.Spec.OperatorClientCertSpec = nil

					// Deploy cluster
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"operator client cert is not specified").
						Validate(err)
				})
			})
		})

		Context("metadata", func() {
			Context("negative", func() {
				It("rejects empty cluster name", func() {
					cName := test.GetNamespacedName("", clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 1)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"\"\" is invalid:",
							"metadata.name: Required value: name or generateName is required").
						WithCauses(metav1.StatusCause{
							Type:    metav1.CauseTypeFieldValueRequired,
							Message: "Required value: name or generateName is required",
							Field:   "metadata.name",
						}).
						Validate(err)
				})

				It("rejects empty namespace name", func() {
					cName := test.GetNamespacedName(clusterNamespacedName.Name, "")
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 1)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// err is not a Kubernetes StatusError,
					// so we need to check the error message
					Expect(err.Error()).To(Or(
						ContainSubstring("an empty namespace may not be set during creation"),
					))
				})

				It("rejects cluster name with spaces", func() {
					cName := test.GetNamespacedName("my cluster", clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 1)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("AerospikeCluster.asdb.aerospike.com \"my cluster\" is invalid:",
							"metadata.name: Invalid value: \"my cluster\": a lowercase RFC 1123 subdomain ",
							"must consist of lower case alphanumeric characters,",
							"'-' or '.', and must start and end with an alphanumeric character (e.g. 'example.com',",
							"regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')").
						Validate(err)
				})

				It("rejects cluster name with uppercase characters", func() {
					cName := test.GetNamespacedName("MyCluster", clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 1)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("AerospikeCluster.asdb.aerospike.com \"MyCluster\" is invalid:",
							"metadata.name: Invalid value: \"MyCluster\": a lowercase RFC 1123 subdomain",
							"must consist of lower case alphanumeric characters,",
							"'-' or '.', and must start and end with an alphanumeric character (e.g. 'example.com',",
							"regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')").
						Validate(err)
				})

				// cluster.Name is used as the headless-service name (and LB service base).
				// Kubernetes validates service names as DNS-1035 labels, which requires
				// the first character to be a lowercase letter — digits are not allowed.
				// cluster.Name is immutable in Kubernetes, so this is checked at CREATE only.
				It("rejects cluster name starting with a digit (invalid DNS-1035 service name)", func() {
					cName := test.GetNamespacedName("1mycluster", clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"cluster name \"1mycluster\" is not a valid Kubernetes service name (DNS-1035)",
							"start with an alphabetic character").
						Validate(err)
				})

				// Projected label rune count: cluster name + 10 (3 hyphens + 7 for MaxRackID)
				// + 3 (revision placeholder) + 10 (controller-revision hash upper bound) = 23
				// fixed runes; name can be at most 40 for 63 (40+23=63).
				It("rejects cluster name longer than 40 chars (projected Pod label value would exceed 63)", func() {
					// 48 chars: 48 + 10 + 3 + 10 = 71 > 63.
					longName := strings.Repeat("a", 48)
					cName := test.GetNamespacedName(longName, clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"Pod label value would exceed the",
							"63-character DNS label limit",
							"revision placeholder = 3",
							"total = 71",
							"reduce by 8",
						).Validate(err)
				})

				It("rejects when cluster namespace is not found", func() {
					cName := test.GetNamespacedName(clusterNamespacedName.Name, "default ns")
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 1)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings("namespaces \"default ns\" not found").
						Validate(err)
				})
			})
			Context("positive", func() {
				It("accepts cluster name starting with a lowercase letter", func() {
					cName := test.GetNamespacedName("valid-cluster", clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})

				// 40 (name) + 10 (Aerospike fixed) + 3 (min revision placeholder) + 10 (K8s) = 63.
				It("accepts cluster name of exactly 40 chars (at projected Pod label value limit)", func() {
					exactName := strings.Repeat("a", 40)
					cName := test.GetNamespacedName(exactName, clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)

					err := envtests.K8sClient.Create(ctx, aeroCluster)

					Expect(err).To(Succeed())
				})
			})
		})

		Context("spec.maxUnavailable", func() {
			Context("negative", func() {
				// Bug: Improve response message string to indicate acceptable value is 1 and not 2.
				// Current string "maxUnavailable 2 cannot be greater than or equal to 2" is not a clear message
				It("rejects maxUnavailable >= RF across all namespaces", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					maxUnav := intstr.FromInt32(2)
					aeroCluster.Spec.MaxUnavailable = &maxUnav
					// Ensure PDB is not disabled so MaxUnavailable is validated
					aeroCluster.Spec.DisablePDB = nil

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"maxUnavailable 2 is invalid",
							"value must be less than the minimum replication factor").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeAccessControl", func() {
			Context("negative", func() {
				It("rejects when security is disabled but access control is specified", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					// Remove security config so IsSecurityEnabled returns false
					delete(aeroCluster.Spec.AerospikeConfig.Value, asdbv1.ConfKeySecurity)
					// AerospikeAccessControl is already set on the dummy cluster; keep it set

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"security is disabled but access control is specified").
						Validate(err)
				})
			})
		})

		Context("spec.rackConfig", func() {
			Context("negative", func() {
				It("rejects negative rack ID", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					// Add a rack with an ID that is too large or invalid structure
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: -1}, // Negative rack ID
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					// Webhook response validation
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix,
							"Invalid value: -1",
							"spec.rackConfig.racks",
							".id in body should be greater than or equal to 0").
						Validate(err)
				})

				It("rejects rack id above 1000000 (Maximum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: asdbv1.MaxRackID + 1},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "id").
						Validate(err)
				})

				It("rejects negative rollingUpdateBatchSize", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					negVal := intstr.FromInt32(-1)
					aeroCluster.Spec.RackConfig.RollingUpdateBatchSize = &negVal

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"can not use negative spec.rackConfig.rollingUpdateBatchSize: -1").
						Validate(err)
				})

				It("rejects negative scaleDownBatchSize", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					negVal := intstr.FromInt32(-1)
					aeroCluster.Spec.RackConfig.ScaleDownBatchSize = &negVal

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"can not use negative spec.rackConfig.scaleDownBatchSize: -1").
						Validate(err)
				})

				It("rejects namespace name in rackConfig.Namespaces containing spaces", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test ns"},
						Racks:      []asdbv1.Rack{{ID: 1}},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"namespace name `test ns` cannot have spaces",
							"Namespaces [test ns]").
						Validate(err)
				})
			})
		})

		Context("spec.validationPolicy", func() {
			Context("defaults", func() {
				It("defaults to {skipWorkDirValidate: false} when not set", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					Expect(aeroCluster.Spec.ValidationPolicy).To(BeNil())

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(fetched.Spec.ValidationPolicy).ToNot(BeNil())
					Expect(fetched.Spec.ValidationPolicy.SkipWorkDirValidate).To(BeFalse())
				})
			})
		})

		Context("spec.aerospikeNetworkPolicy", func() {
			Context("defaults", func() {
				It("defaults access types to hostInternal/hostExternal when not set", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy = asdbv1.AerospikeNetworkPolicy{}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(fetched.Spec.AerospikeNetworkPolicy.AccessType).To(Equal(asdbv1.AerospikeNetworkTypeHostInternal))
					Expect(fetched.Spec.AerospikeNetworkPolicy.AlternateAccessType).To(Equal(asdbv1.AerospikeNetworkTypeHostExternal))
					Expect(fetched.Spec.AerospikeNetworkPolicy.TLSAccessType).To(Equal(asdbv1.AerospikeNetworkTypeHostInternal))
					Expect(fetched.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType).
						To(Equal(asdbv1.AerospikeNetworkTypeHostExternal))
				})
			})

			Context("negative", func() {
				It("rejects invalid access type (Enum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.AerospikeNetworkPolicy.AccessType = asdbv1.AerospikeNetworkType("notValidAccess")

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "access").
						Validate(err)
				})

				It("rejects fabric type other than customInterface when set (Enum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.AerospikeNetworkPolicy.FabricType = asdbv1.AerospikeNetworkTypePod

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "fabric").
						Validate(err)
				})

				It("rejects tlsFabric type other than customInterface when set (Enum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
					aeroCluster.Spec.AerospikeNetworkPolicy.TLSFabricType = asdbv1.AerospikeNetworkTypePod

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "tlsFabric").
						Validate(err)
				})

				DescribeTable("rejects networkLoadBalancer on access and tlsAccess",
					func(set func(*asdbv1.AerospikeNetworkPolicy), field string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 1)
						set(&aeroCluster.Spec.AerospikeNetworkPolicy)

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, field).
							Validate(err)
					},
					Entry("access", func(policy *asdbv1.AerospikeNetworkPolicy) {
						policy.AccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					}, "access"),
					Entry("tlsAccess", func(policy *asdbv1.AerospikeNetworkPolicy) {
						policy.TLSAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					}, "tlsAccess"),
				)

				It("rejects networkLoadBalancer when the matching address is empty", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "loadBalancerAlternateAccessAddress").
						Validate(err)
				})

				It("rejects networkLoadBalancer when the TLS address is empty", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "loadBalancerTLSAlternateAccessAddress").
						Validate(err)
				})

				It("rejects networkLoadBalancer when only one of the two addresses is set", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "10.1.2.3"

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "loadBalancerTLSAlternateAccessAddress").
						Validate(err)
				})

				It("rejects networkLoadBalancer when the init image is older than the minimum", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec = &asdbv1.AerospikeInitContainerSpec{
						ImageNameAndTag: "aerospike-kubernetes-init:2.5.5",
					}
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "203.0.113.10"

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "networkLoadBalancer", "2.5.5", "2.6.0").
						Validate(err)
				})

				It("rejects tlsAlternateAccess networkLoadBalancer when no TLS service port is configured", func() {
					// The dummy cluster has no TLS in its network config.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerTLSAlternateAccessAddress = "203.0.113.11"

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "tlsAlternateAccess", "no TLS service port").
						Validate(err)
				})

				DescribeTable("rejects a load balancer address that is not an IP or FQDN",
					func(address, field string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						setNLBAddress(&aeroCluster.Spec.AerospikeNetworkPolicy, field, address)

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix, field).
							Validate(err)
					},
					Entry("port", "10.0.0.5:3000", "loadBalancerAlternateAccessAddress"),
					Entry("uppercase IPv6", "2001:DB8::1", "loadBalancerAlternateAccessAddress"),
					Entry("uppercase FQDN", "Aerospike-NLB.Example.COM", "loadBalancerTLSAlternateAccessAddress"),
					Entry("single-label name", "localhost", "loadBalancerAlternateAccessAddress"),
					Entry("underscore", "not_a_host.example.com", "loadBalancerAlternateAccessAddress"),
					Entry("URL", "http://aerospike-nlb.example.com", "loadBalancerAlternateAccessAddress"),
					Entry("CIDR", "10.0.0.0/24", "loadBalancerAlternateAccessAddress"),
					Entry("bracketed IPv6", "[2001:db8::1]", "loadBalancerAlternateAccessAddress"),
					Entry("free text", "not a name", "loadBalancerAlternateAccessAddress"),
				)

				DescribeTable("rejects an IPv6 load balancer address without advertise-ipv6",
					func(field string) {
						// tlsAlternateAccess: networkLoadBalancer needs a TLS service port.
						aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
						setNLBAddress(&aeroCluster.Spec.AerospikeNetworkPolicy, field, "2001:db8::1")

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(testutil.WebhookErrorPrefix, field, "is an IPv6 address", "advertise-ipv6").
							Validate(err)
					},
					Entry("alternate access", "loadBalancerAlternateAccessAddress"),
					Entry("TLS alternate access", "loadBalancerTLSAlternateAccessAddress"),
				)

				It("rejects turning advertise-ipv6 off while the load balancer address is IPv6", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					setNLBAddress(&aeroCluster.Spec.AerospikeNetworkPolicy, "loadBalancerAlternateAccessAddress", "2001:db8::1")
					setAdvertiseIPv6(aeroCluster, true)
					setInitImageTag(aeroCluster, ipv6InitImageTag)
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					setAdvertiseIPv6(current, false)

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "loadBalancerAlternateAccessAddress",
							"is an IPv6 address", "advertise-ipv6").
						Validate(err)
				})
			})

			Context("positive", func() {
				It("accepts an unused load balancer address when networkLoadBalancer is not selected", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeHostExternal
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "not a name"

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("accepts networkLoadBalancer with a 2.6.0 dev init image", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec = &asdbv1.AerospikeInitContainerSpec{
						ImageNameAndTag: "aerospike-kubernetes-init:2.6.0-dev1",
					}
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "203.0.113.10"

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				It("accepts changing alternateAccess away from networkLoadBalancer", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "aerospike-nlb.example.com"
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					fetched.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeHostExternal

					Expect(envtests.K8sClient.Update(ctx, fetched)).To(Succeed())

					updated, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(updated.Spec.AerospikeNetworkPolicy.AlternateAccessType).
						To(Equal(asdbv1.AerospikeNetworkTypeHostExternal))
				})

				It("accepts networkLoadBalancer when multiPodPerHost is false and the matching address is set", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.PodSpec.MultiPodPerHost = ptr.To(false)
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "aerospike-nlb.example.com"

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(fetched.Spec.PodSpec.MultiPodPerHost).To(Equal(ptr.To(false)))
					Expect(fetched.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress).
						To(Equal("aerospike-nlb.example.com"))
				})

				It("accepts networkLoadBalancer when multiPodPerHost is true and the matching address is set", func() {
					// tlsAlternateAccess: networkLoadBalancer needs a TLS service port.
					aeroCluster := testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.PodSpec.MultiPodPerHost = ptr.To(true)
					aeroCluster.Spec.AerospikeNetworkPolicy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress = "aerospike-nlb.example.com"
					aeroCluster.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
					aeroCluster.Spec.AerospikeNetworkPolicy.LoadBalancerTLSAlternateAccessAddress = "aerospike-nlb-tls.example.com"

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(fetched.Spec.PodSpec.MultiPodPerHost).To(Equal(ptr.To(true)))
					Expect(fetched.Spec.AerospikeNetworkPolicy.AlternateAccessType).To(
						Equal(asdbv1.AerospikeNetworkTypeNetworkLoadBalancer))
					Expect(fetched.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType).To(
						Equal(asdbv1.AerospikeNetworkTypeNetworkLoadBalancer))
					Expect(fetched.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress).To(
						Equal("aerospike-nlb.example.com"))
					Expect(fetched.Spec.AerospikeNetworkPolicy.LoadBalancerTLSAlternateAccessAddress).To(
						Equal("aerospike-nlb-tls.example.com"))
				})

				DescribeTable("accepts networkLoadBalancer with host networking",
					func(tlsNLB bool) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						if tlsNLB {
							// tlsAlternateAccess: networkLoadBalancer needs a TLS service port.
							aeroCluster = testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
						}

						aeroCluster.Spec.PodSpec.HostNetwork = true
						aeroCluster.Spec.PodSpec.MultiPodPerHost = ptr.To(false)

						policy := &aeroCluster.Spec.AerospikeNetworkPolicy
						policy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
						policy.LoadBalancerAlternateAccessAddress = "aerospike-nlb.example.com"

						if tlsNLB {
							policy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
							policy.LoadBalancerTLSAlternateAccessAddress = "aerospike-nlb-tls.example.com"
						}

						Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

						fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())
						Expect(fetched.Spec.PodSpec.HostNetwork).To(BeTrue())
						Expect(fetched.Spec.AerospikeNetworkPolicy.AlternateAccessType).To(
							Equal(asdbv1.AerospikeNetworkTypeNetworkLoadBalancer))

						if tlsNLB {
							Expect(fetched.Spec.AerospikeNetworkPolicy.TLSAlternateAccessType).To(
								Equal(asdbv1.AerospikeNetworkTypeNetworkLoadBalancer))
						}
					},
					Entry("alternateAccess", false),
					Entry("alternateAccess and tlsAlternateAccess", true),
				)

				DescribeTable("accepts an IPv4 address, an FQDN, or, with advertise-ipv6, an IPv6 address",
					func(alternate, tls string, tlsNLB, advertiseIPv6 bool) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						if tlsNLB {
							// tlsAlternateAccess: networkLoadBalancer needs a TLS service port.
							aeroCluster = testCluster.CreateBasicTLSCluster(clusterNamespacedName, 2)
						}

						policy := &aeroCluster.Spec.AerospikeNetworkPolicy
						if alternate != "" {
							policy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
							policy.LoadBalancerAlternateAccessAddress = alternate
						}

						if tlsNLB {
							policy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
							policy.LoadBalancerTLSAlternateAccessAddress = tls
						}

						if advertiseIPv6 {
							setAdvertiseIPv6(aeroCluster, true)
							setInitImageTag(aeroCluster, ipv6InitImageTag)
						}

						Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

						fetched, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())
						Expect(fetched.Spec.AerospikeNetworkPolicy.LoadBalancerAlternateAccessAddress).To(Equal(alternate))

						if tlsNLB {
							Expect(fetched.Spec.AerospikeNetworkPolicy.LoadBalancerTLSAlternateAccessAddress).To(Equal(tls))
						}
					},
					Entry("IPv4", "10.0.0.5", "", false, false),
					Entry("IPv6 with advertise-ipv6", "2001:db8::1", "", false, true),
					Entry("FQDN with trailing dot", "aerospike-nlb.example.com.", "", false, false),
					Entry("TLS address only, IPv6 with advertise-ipv6", "", "2001:db8::1", true, true),
					Entry("both alternate and TLS addresses", "10.0.0.5", "aerospike-nlb-tls.example.com", true, false),
				)
			})
		})

		Context("spec.ignoreSidecarFailure", func() {
			Context("negative", func() {
				It("rejects invalid ignoreSidecarFailure type (non-boolean)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)

					raw, err := json.Marshal(aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					var obj map[string]interface{}
					Expect(json.Unmarshal(raw, &obj)).To(Succeed())

					spec := obj["spec"].(map[string]interface{})
					spec["ignoreSidecarFailure"] = "yes"

					cluster := &unstructured.Unstructured{Object: obj}
					err = envtests.K8sClient.Create(ctx, cluster)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.MutatingClusterWebhookErrorPrefix,
							"ignoreSidecarFailure",
							"cannot unmarshal string",
						).
						Validate(err)
				})
			})
		})
	})

	Context("Update validation", func() {
		const updateValidationClusterName = "update-validation-cluster"

		updateValidationClusterNamespacedName := uniqueNamespacedName(updateValidationClusterName)

		AfterEach(func() {
			// Delete the cluster after each test
			deleteCluster(ctx, updateValidationClusterNamespacedName)
		})

		Context("spec.image", func() {
			BeforeEach(func() {
				aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 3)
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			Context("negative", func() {
				DescribeTable("rejects invalid image on update",
					func(image string, msgSubs ...string) {
						current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())

						current.Spec.Image = image
						err = envtests.K8sClient.Update(ctx, current)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(msgSubs...).
							Validate(err)
					},
					Entry("invalid image edition", "InvalidImage",
						testutil.WebhookErrorPrefix,
						"image \"InvalidImage\" is not supported",
						"only Enterprise and Federal editions are allowed"),
					Entry("version below base", testutil.InvalidImage,
						testutil.WebhookErrorPrefix,
						"image version 3.0.0.4 not supported. Base version 6.0.0.0"),
					Entry("empty 'Image' string (CRD MinLength=1)", "",
						testutil.CRDSchemaErrorPrefix,
						"spec.image: Invalid value: \"\"",
						"should be at least 1 chars long"),
				)
			})
		})

		Context("spec.image and enforce-fips (edition change)", func() {
			const (
				// Federal images are no longer published after LatestFederalServerVersion (8.2.0.0).
				federalImage = testutil.BaseFederalImage + ":" + testutil.LatestFederalServerVersion
				ubuntuImage  = testutil.BaseEnterpriseImage + ":8.2.1.0"
				ubiImage     = testutil.BaseEnterpriseImage + "-ubi:8.2.1.0"
			)

			// setSpec sets the image and service.enforce-fips. An enforce value of false removes the key.
			setSpec := func(aeroCluster *asdbv1.AerospikeCluster, image string, enforce bool) {
				aeroCluster.Spec.Image = image

				serviceConf := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
				if enforce {
					serviceConf[asdbv1.ConfKeyEnforceFIPS] = true
				} else {
					delete(serviceConf, asdbv1.ConfKeyEnforceFIPS)
				}
			}

			// createCluster deploys a PKIOnly cluster with the given spec and returns it from the API.
			createCluster := func(image string, enforce bool) *asdbv1.AerospikeCluster {
				GinkgoHelper()

				aeroCluster := testCluster.CreatePKIAuthEnabledCluster(updateValidationClusterNamespacedName, 2)
				setSpec(aeroCluster, image, enforce)
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())

				return current
			}

			DescribeTable("allows on update",
				func(oldImage string, oldEnforce bool, newImage string, newEnforce bool) {
					current := createCluster(oldImage, oldEnforce)

					setSpec(current, newImage, newEnforce)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				},
				Entry("federal to enterprise UBI with enforce-fips", federalImage, false, ubiImage, true),
				// Federal 8.2.0 does not accept enforce-fips, so going back must remove it.
				Entry("enterprise UBI with enforce-fips to federal, enforce-fips removed",
					ubiImage, true, federalImage, false),
				Entry("enterprise UBI, enforce-fips turned on", ubiImage, false, ubiImage, true),
				Entry("enterprise UBI, enforce-fips turned off", ubiImage, true, ubiImage, false),
			)

			DescribeTable("rejects on update",
				func(oldImage string, oldEnforce bool, newImage string, newEnforce bool, msg string) {
					current := createCluster(oldImage, oldEnforce)

					setSpec(current, newImage, newEnforce)
					err := envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, msg).
						Validate(err)
				},
				Entry("federal to enterprise UBI without enforce-fips", federalImage, false, ubiImage, false,
					"federal to enterprise edition upgrade is allowed only in FIPS mode: set service.enforce-fips to true"),
				Entry("federal to enterprise non-UBI", federalImage, false, ubuntuImage, false,
					"federal to enterprise edition upgrade requires a UBI image"),
				Entry("enterprise UBI to non-UBI with enforce-fips", ubiImage, true, ubuntuImage, true,
					"service.enforce-fips can be true only with a UBI enterprise image"),
				Entry("enterprise UBI without enforce-fips to federal", ubiImage, false, federalImage, false,
					"enterprise to federal edition upgrade is allowed only from a UBI image with service.enforce-fips set to true"),
				Entry("enterprise non-UBI to federal", ubuntuImage, false, federalImage, false,
					"enterprise to federal edition upgrade is allowed only from a UBI image with service.enforce-fips set to true"),
				// The federal 8.2.0 config schema has no enforce-fips.
				Entry("enterprise UBI with enforce-fips to federal, enforce-fips kept", ubiImage, true, federalImage, true,
					"Additional property enforce-fips is not allowed"),
				Entry("federal, enforce-fips turned on", federalImage, false, federalImage, true,
					"Additional property enforce-fips is not allowed"),
			)

			Context("while a federal to enterprise upgrade is in progress", func() {
				const inProgressErr = "service.enforce-fips must stay true until the federal to enterprise " +
					"edition upgrade completes"

				// setStatusImage sets the image the operator last completed a rollout with.
				setStatusImage := func(aeroCluster *asdbv1.AerospikeCluster, image string) {
					GinkgoHelper()

					aeroCluster.Status.Image = image
					Expect(envtests.K8sClient.Status().Update(ctx, aeroCluster)).To(Succeed())
				}

				// startUpgrade returns a cluster with the UBI image in spec and the federal image in status.
				startUpgrade := func() *asdbv1.AerospikeCluster {
					GinkgoHelper()

					current := createCluster(federalImage, false)
					setStatusImage(current, federalImage)

					setSpec(current, ubiImage, true)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

					return current
				}

				It("rejects turning off enforce-fips, and allows it once the upgrade completes", func() {
					current := startUpgrade()

					setSpec(current, ubiImage, false)
					err := envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, inProgressErr).
						Validate(err)

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					setStatusImage(current, ubiImage)

					setSpec(current, ubiImage, false)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows going back to federal", func() {
					current := startUpgrade()

					setSpec(current, federalImage, false)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows other changes while enforce-fips is true", func() {
					current := startUpgrade()

					current.Spec.Size = 3
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})
			})
		})

		Context("spec.size", func() {
			BeforeEach(func() {
				aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 3)
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			Context("negative", func() {
				DescribeTable("rejects invalid size on update",
					func(size int32, msgSubs ...string) {
						current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())

						current.Spec.Size = size
						err = envtests.K8sClient.Update(ctx, current)
						Expect(err).To(HaveOccurred())
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(msgSubs...).
							Validate(err)
					},
					Entry("zero size (Minimum)", int32(0),
						testutil.CRDSchemaErrorPrefix,
						"spec.size: Invalid value: 0"),
					Entry("size above 256 (Maximum)", int32(257),
						testutil.CRDSchemaErrorPrefix,
						"spec.size: Invalid value: 257",
						"should be less than or equal to 256"),
				)
			})
		})

		Context("spec.aerospikeAccessControl.adminPolicy", func() {
			BeforeEach(func() {
				aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 2)
				aeroCluster.Spec.AerospikeAccessControl.AdminPolicy = &asdbv1.AerospikeClientAdminPolicy{
					Timeout: 0,
				}
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			Context("negative", func() {
				It("rejects negative adminPolicy timeout on update (Minimum)", func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeAccessControl.AdminPolicy.Timeout = -1
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.CRDSchemaErrorPrefix,
							"Invalid value: -1",
							"timeout in body should be greater than or equal to 0").
						Validate(err)
				})
			})
		})

		Context("spec.podSpec", func() {
			BeforeEach(func() {
				aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 3)
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			Context("negative", func() {
				It("rejects when MultiPodPerHost is changed", func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					// Toggle MultiPodPerHost to trigger "cannot update MultiPodPerHost setting"
					current.Spec.PodSpec.MultiPodPerHost = ptr.To(false)
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"denied the request:",
							"cannot update MultiPodPerHost setting").
						Validate(err)
				})

				It("rejects dnsPolicy Default on update", func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					defaultDNS := v1.DNSDefault
					current.Spec.PodSpec.InputDNSPolicy = &defaultDNS
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix, "dnsPolicy: Default is not supported").
						Validate(err)
				})
			})
			Context("positive", func() {
				// Add positive update podSpec tests here
			})
		})

		Context("spec.aerospikeConfig (service)", func() {
			BeforeEach(func() {
				envtests.GlobalWarnings.Reset()

				aeroCluster := testCluster.CreateAerospikeClusterPost640(
					updateValidationClusterNamespacedName, 1, testutil.GetEnterpriseImage(testutil.CgroupMemTrackingServerVersion),
				)
				aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface {
				})[asdbv1.ConfigKeyCgroupMemTracking] = true
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			Context("negative", func() {
				It("warns when cgroup-mem-tracking is removed (version >= "+testutil.CgroupMemTrackingServerVersion+")", func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					delete(current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{}),
						asdbv1.ConfigKeyCgroupMemTracking)

					Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})

				It("warns when cgroup-mem-tracking is set to false "+
					"(version >= "+testutil.CgroupMemTrackingServerVersion+")", func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeConfig.
						Value[asdbv1.ConfKeyService].(map[string]interface{})[asdbv1.ConfigKeyCgroupMemTracking] = false

					Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})
			})

			Context("positive", func() {
				It("does not warn when cgroup-mem-tracking remains true "+
					"(version >= "+testutil.CgroupMemTrackingServerVersion+")", func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Size = 1

					Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring(asdbv1.ConfigKeyCgroupMemTracking)))
				})
			})
		})

		Context("spec.aerospikeConfig (checkpoint config changes)", func() {
			const ckptMemNsName = "mem-ns"

			BeforeEach(func() {
				envtests.GlobalWarnings.Reset()

				aeroCluster := testCluster.CreateAerospikeClusterPost640(
					updateValidationClusterNamespacedName, 1,
					testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
				)
				setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
				aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
				// Add a pure in-memory namespace so the data-size warning test has a target.
				addSCInMemoryNamespace(aeroCluster, ckptMemNsName)
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
			})

			It("warns when index-checkpoint-path is changed", func() {
				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())

				// Change the path to a different subpath of the workdir volume — no new volume needed.
				current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})[asdbv1.
					ConfKeyServiceIndexCheckpointPath] = "/opt/aerospike/index-ckpt-2"

				Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
				Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring("index-checkpoint-path changed")))
			})

			It("warns when data-size changes on a checkpointed namespace", func() {
				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())

				for _, nsIface := range current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{}) {
					ns := nsIface.(map[string]interface{})
					if ns[asdbv1.ConfKeyName] == ckptMemNsName {
						ns[asdbv1.ConfKeyStorageEngine].(map[string]interface{})[asdbv1.ConfKeyDataSize] = 2 * 1073741824
						break
					}
				}

				Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
				Expect(envtests.GlobalWarnings.Warnings).To(ContainElement(ContainSubstring("data-size changed")))
			})

			It("rejects an image upgrade to the index-checkpoint GA version while it is still listed in previewFeatures",
				func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Image = testutil.GetEnterpriseImage(testutil.IndexCheckpointGAServerVersion)

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint", "is not a preview feature", "remove it from spec.previewFeatures").
						Validate(err)
				})

			It("allows an image upgrade to the index-checkpoint GA version when previewFeatures drops it in the same update",
				func() {
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Image = testutil.GetEnterpriseImage(testutil.IndexCheckpointGAServerVersion)
					current.Spec.PreviewFeatures = nil

					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

					// Rolling back needs the opt-in again, in the same update as the image.
					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Image = testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion)

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.WebhookErrorPrefix,
							"index-checkpoint-path", "not listed in spec.previewFeatures").
						Validate(err)

					current.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

			Context("when checkpointing is enabled for the first time", func() {
				// Use a separate cluster without any SC in-memory namespace, so that
				// stripping and re-adding index-checkpoint-path is always valid.
				const firstTimeClusterName = "ckpt-first-time-cluster"

				firstTimeClusterNSN := uniqueNamespacedName(firstTimeClusterName)

				BeforeEach(func() {
					envtests.GlobalWarnings.Reset()

					aeroCluster := testCluster.CreateAerospikeClusterPost640(
						firstTimeClusterNSN, 1, testutil.GetEnterpriseImage(testutil.IndexCheckpointPreviewServerVersion),
					)
					setCheckpointPath(aeroCluster, indexCheckpointWorkdirPath)
					aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				})

				AfterEach(func() {
					deleteCluster(ctx, firstTimeClusterNSN)
				})

				It("does not warn", func() {
					// Strip checkpointing — valid because there is no SC in-memory namespace.
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, firstTimeClusterNSN)
					Expect(err).ToNot(HaveOccurred())

					delete(current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{}),
						asdbv1.ConfKeyServiceIndexCheckpointPath)
					current.Spec.PreviewFeatures = nil

					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

					// Re-enable via workdir path (no new PVC needed — workdir already covers it).
					envtests.GlobalWarnings.Reset()

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, firstTimeClusterNSN)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})[asdbv1.
						ConfKeyServiceIndexCheckpointPath] = indexCheckpointWorkdirPath
					current.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureIndexCheckpoint}

					Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
					Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring("checkpoint")))
				})
			})

			It("does not warn when checkpoint config is unchanged", func() {
				current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())

				current.Spec.PodSpec.AerospikeObjectMeta.Labels = map[string]string{"test": "noop"}

				Expect(envtests.WarningK8sClient.Update(ctx, current)).ToNot(HaveOccurred())
				Expect(envtests.GlobalWarnings.Warnings).NotTo(ContainElement(ContainSubstring("checkpoint")))
			})
		})

		Context("spec.operations", func() {
			Context("negative", func() {
				It("rejects invalid operation kind on update (Enum)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Operations = []asdbv1.OperationSpec{
						{Kind: asdbv1.OperationKind("NotAValidKind"), ID: "x"},
					}

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "spec.operations", "kind").
						Validate(err)
				})

				It("rejects empty operation id on update (MinLength=1)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Operations = []asdbv1.OperationSpec{
						{Kind: asdbv1.OperationWarmRestart, ID: ""},
					}

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "spec.operations", "id").
						Validate(err)
				})

				It("rejects operation id longer than 20 characters on update (MaxLength=20)", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Operations = []asdbv1.OperationSpec{
						{Kind: asdbv1.OperationWarmRestart, ID: strings.Repeat("a", 21)},
					}

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(testutil.CRDSchemaErrorPrefix, "spec.operations", "id").
						Validate(err)
				})
			})
		})

		Context("spec.aerospikeConfig (namespace)", func() {
			Context("negative", func() {
				It("rejects update when AP in-memory namespace persistence devices has invalid type", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceMemoryWithDevices("test", 2, []interface{}{testutil.DefaultDevicePath}),
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					currentNamespaces := current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					currentNamespaces[0] = apNamespaceMemoryInvalidDevicesType("test", 2)

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							"\"vaerospikecluster.kb.io\"",
							"namespace storage devices must be a list, got string",
						).
						Validate(err)
				})

				It("rejects update when AP namespace points to persistence device not in storage config", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceDeviceWithPath("test", 2, testutil.DefaultDevicePath),
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					currentNamespaces := current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					currentNsMap := currentNamespaces[0].(map[string]interface{})
					currentNsMap["storage-engine"] = map[string]interface{}{
						"type":    "device",
						"devices": []interface{}{"/missing/dev/device1"},
					}

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							"\"vaerospikecluster.kb.io\"",
							"namespace storage device related devicePath /missing/dev/device1 not found in Storage config",
						).
						Validate(err)
				})

				It("rejects update that adds sindex-type mount not in storage config", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 2)
					aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
						apNamespaceMemoryDataSizeOnly("test", 2),
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					currentNamespaces := current.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
					currentNamespaces[0] = apNamespaceDeviceWithIndexMounts("test", 2, asdbv1.ConfKeySindexType,
						[]interface{}{"/mnt/sindex"})

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"namespace sindex-type mount /mnt/sindex not found in Storage config",
						).
						Validate(err)
				})
			})
		})

		Context("while the cluster is being deleted", func() {
			const holdFinalizer = "test.aerospike.com/hold"

			var current *asdbv1.AerospikeCluster

			BeforeEach(func() {
				aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 2)
				aeroCluster.Finalizers = []string{holdFinalizer}
				Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
				Expect(envtests.K8sClient.Delete(ctx, aeroCluster)).To(Succeed())

				var err error

				current, err = testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
				Expect(err).ToNot(HaveOccurred())
				Expect(current.DeletionTimestamp).ToNot(BeNil())
			})

			// Runs before the outer AfterEach, which waits for the cluster to be gone.
			AfterEach(func() {
				removeHoldFinalizer(ctx, updateValidationClusterNamespacedName)
			})

			It("rejects a spec change that fails validation", func() {
				current.Spec.Image = "aerospike/aerospike-server-enterprise:5.0.0.0"

				err := envtests.K8sClient.Update(ctx, current)
				Expect(err).To(HaveOccurred())

				envtests.NewStatusErrorMatcher().
					WithMessageSubstrings(testutil.WebhookErrorPrefix, "image version 5.0.0.0 not supported").
					Validate(err)
			})
		})

		Context("spec.ignoreSidecarFailure", func() {
			Context("positive", func() {
				It("allows toggling ignoreSidecarFailure during InProgress phase and copies spec to status", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(updateValidationClusterNamespacedName, 2)
					aeroCluster.Spec.IgnoreSidecarFailure = ptr.To(false)
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					current.Status.Phase = asdbv1.AerospikeClusterInProgress
					Expect(envtests.K8sClient.Status().Update(ctx, current)).To(Succeed())

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(current.Status.Phase).To(Equal(asdbv1.AerospikeClusterInProgress))

					By("patching ignoreSidecarFailure to true while cluster is InProgress")

					current.Spec.IgnoreSidecarFailure = ptr.To(true)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

					By("mirroring updated spec into status via CopySpecToStatus")
					seedClusterStatusFromSpec(ctx, updateValidationClusterNamespacedName)

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(current.Spec.IgnoreSidecarFailure).ToNot(BeNil())
					Expect(*current.Spec.IgnoreSidecarFailure).To(BeTrue())
					Expect(current.Status.IgnoreSidecarFailure).ToNot(BeNil())
					Expect(*current.Status.IgnoreSidecarFailure).To(Equal(*current.Spec.IgnoreSidecarFailure))

					By("patching ignoreSidecarFailure back to false while cluster is still InProgress")

					current.Spec.IgnoreSidecarFailure = ptr.To(false)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

					seedClusterStatusFromSpec(ctx, updateValidationClusterNamespacedName)

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, updateValidationClusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())
					Expect(current.Spec.IgnoreSidecarFailure).ToNot(BeNil())
					Expect(*current.Spec.IgnoreSidecarFailure).To(BeFalse())
					Expect(current.Status.IgnoreSidecarFailure).ToNot(BeNil())
					Expect(*current.Status.IgnoreSidecarFailure).To(Equal(*current.Spec.IgnoreSidecarFailure))
				})
			})
		})
	})
})

// addInMemoryNamespace appends a shadowless in-memory namespace — the cheapest namespace
// shape, needing no backing volume — with optional extra config keys merged in.
func addInMemoryNamespace(aeroCluster *asdbv1.AerospikeCluster, name string, extra map[string]interface{}) {
	ns := map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: 2,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			asdbv1.ConfKeyType:     "memory",
			asdbv1.ConfKeyDataSize: 1073741824,
		},
	}
	for k, v := range extra {
		ns[k] = v
	}

	nsList := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
	aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = append(nsList, ns)
}

// addSCInMemoryNamespace appends a pure in-memory SC namespace (data-size only, no device/file
// backing) with optional extra config keys merged in. RF is set to match the cluster size (1) so
// the SC RF ≤ cluster-size constraint is satisfied.
func addSCInMemoryNamespace(aeroCluster *asdbv1.AerospikeCluster,
	name string, extra ...map[string]interface{}) {
	ns := map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: int(aeroCluster.Spec.Size),
		asdbv1.ConfKeyStrongConsistency: true,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			asdbv1.ConfKeyType:     "memory",
			asdbv1.ConfKeyDataSize: 1073741824,
		},
	}

	for _, m := range extra {
		for k, v := range m {
			ns[k] = v
		}
	}

	nsList := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
	aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = append(nsList, ns)
}

// addSCInMemoryDeviceBackedNamespace appends a device-backed in-memory SC namespace with optional
// extra config keys merged in. RF is set to match the cluster size so the SC RF ≤ cluster-size
// constraint is satisfied. A Block-mode PVC volume is also added to spec.storage so the webhook's
// device-path-in-storage check passes.
func addSCInMemoryDeviceBackedNamespace(
	aeroCluster *asdbv1.AerospikeCluster, name, devicePath string, extra map[string]interface{},
) {
	ns := map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: int(aeroCluster.Spec.Size),
		asdbv1.ConfKeyStrongConsistency: true,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			asdbv1.ConfKeyType: "memory",
			"devices":          []interface{}{devicePath},
		},
	}
	for k, v := range extra {
		ns[k] = v
	}

	nsList := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
	aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = append(nsList, ns)

	// Register the device path as a Block-mode PVC so validateNamespaceConfig passes.
	aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
		Name: name,
		Source: asdbv1.VolumeSource{
			PersistentVolume: &asdbv1.PersistentVolumeSpec{
				Size:         resource.MustParse("1Gi"),
				StorageClass: testutil.StorageClass,
				VolumeMode:   v1.PersistentVolumeBlock,
			},
		},
		Aerospike: &asdbv1.AerospikeServerVolumeAttachment{Path: devicePath},
	})
}

// setCheckpointPath sets the cluster-wide aerospikeConfig.service.index-checkpoint-path.
// It is a service-context key, not a namespace one.
func setCheckpointPath(aeroCluster *asdbv1.AerospikeCluster, path string) {
	svc := aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
	svc[asdbv1.ConfKeyServiceIndexCheckpointPath] = path

	aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
		Name: "checkpoint-volume",
		Source: asdbv1.VolumeSource{
			PersistentVolume: &asdbv1.PersistentVolumeSpec{
				Size:         resource.MustParse("1Gi"),
				StorageClass: testutil.StorageClass,
				VolumeMode:   v1.PersistentVolumeFilesystem,
			},
		},
		Aerospike: &asdbv1.AerospikeServerVolumeAttachment{Path: path},
	})
}

const ipv6InitImageTag = "aerospike-kubernetes-init:2.6.0"

func setInitImageTag(aeroCluster *asdbv1.AerospikeCluster, nameAndTag string) {
	aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec = &asdbv1.AerospikeInitContainerSpec{
		ImageNameAndTag: nameAndTag,
	}
}

func setAdvertiseIPv6(aeroCluster *asdbv1.AerospikeCluster, enabled bool) {
	aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})[asdbv1.ConfKeyAdvertiseIPv6] =
		enabled
}

// setNLBAddress selects networkLoadBalancer for the alternate access type the address field belongs to.
func setNLBAddress(policy *asdbv1.AerospikeNetworkPolicy, field, address string) {
	if field == "loadBalancerTLSAlternateAccessAddress" {
		policy.TLSAlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
		policy.LoadBalancerTLSAlternateAccessAddress = address

		return
	}

	policy.AlternateAccessType = asdbv1.AerospikeNetworkTypeNetworkLoadBalancer
	policy.LoadBalancerAlternateAccessAddress = address
}

func advertiseIPv6RackConfig() *asdbv1.AerospikeConfigSpec {
	return &asdbv1.AerospikeConfigSpec{
		Value: map[string]interface{}{
			asdbv1.ConfKeyService: map[string]interface{}{asdbv1.ConfKeyAdvertiseIPv6: true},
		},
	}
}
