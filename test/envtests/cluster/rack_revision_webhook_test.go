/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cluster

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

const (
	newRackRevision         = "v2"
	rackRevisionClusterName = "rack-revision-cluster"
	threeCharClusterName    = "abc"
)

// invalidRevisionDeployCase is a struct that contains the revision string and the expected error substrings.
type invalidRevisionDeployCase struct {
	revision string
	subs     []string
}

var _ = Describe("Rack revision webhook validation", func() {
	ctx := context.TODO()
	// Primary test cluster (fixed object name for most rack-revision webhook cases).
	clusterNamespacedName := uniqueNamespacedName(rackRevisionClusterName)

	// Another test cluster (dynamic object name for some rack-revision webhook test cases).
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
		Context("spec.rackConfig (rack revision)", func() {
			Context("negative", func() {
				// Rack revision validation:
				//   • characters (CREATE + UPDATE): lowercase alphanumeric and '-', must
				//     start/end with alphanumeric (IsDNS1123Label — catches uppercase,
				//     dots, underscores, trailing hyphens).
				//   • length (CREATE only): the webhook projects label rune count using
				//     max(len(revision), minRevisionReservation=3) with fixed Aerospike
				//     and K8s (controller-revision hash) overheads. On UPDATE, a related
				//     check uses the longest real StatefulSet name and the same K8s bound.
				It("rejects revision that makes projected Pod label value too long at CREATE", func() {
					// cluster = 3, Aerospike fixed 10, revision 48, K8s 10: 3+10+48+10 = 71.
					cName = test.GetNamespacedName(threeCharClusterName, clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: strings.Repeat("a", 48)}},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"Pod label value would exceed the",
							"63-character DNS label limit",
							"revision placeholder = 48",
							"total = 71",
							"reduce by 8",
						).Validate(err)
				})

				// Table: invalid rack revision strings rejected at CREATE with admission errors.
				// Each row exercises a different IsDNS1123Label / rack-revision rule: uppercase,
				// leading/trailing hyphen, dot (invalid inside a single DNS label), underscore.
				// Expectations use stable message substrings from the validating webhook.
				DescribeTable("rejects invalid rack revision on CREATE",
					func(c invalidRevisionDeployCase) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
							Namespaces: []string{"test"},
							Racks:      []asdbv1.Rack{{ID: 1, Revision: c.revision}},
						}

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(HaveOccurred())

						subs := append([]string{testutil.WebhookErrorPrefix}, c.subs...)
						envtests.NewStatusErrorMatcher().
							WithMessageSubstrings(subs...).
							Validate(err)
					},
					Entry("Rack revision with uppercase letters", invalidRevisionDeployCase{
						revision: "V1",
						subs: []string{
							`rack revision "V1" for rack ID 1 is invalid`,
							"must consist of lower case alphanumeric characters or '-'",
						},
					}),
					Entry("Rack revision with hyphen", invalidRevisionDeployCase{
						revision: "v-",
						subs: []string{
							`rack revision "v-" for rack ID 1 is invalid`,
							"must start and end with an alphanumeric character",
						},
					}),
					Entry("Rack revision with dot", invalidRevisionDeployCase{
						revision: "v.1",
						subs: []string{
							`rack revision "v.1" for rack ID 1 is invalid`,
							"must not contain dots",
						},
					}),
					Entry("Rack revision with underscore", invalidRevisionDeployCase{
						revision: "v_1",
						subs: []string{
							`rack revision "v_1" for rack ID 1 is invalid`,
							"must consist of lower case alphanumeric characters or '-'",
						},
					}),
				)

				// 48 (name) + 10 (Aerospike fixed) + 3 (placeholder) + 10 (K8s) = 71.
				It("rejects cluster name too long for projected Pod label (with rack config)", func() {
					longName := strings.Repeat("a", 48)
					cName = test.GetNamespacedName(longName, clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}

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

				It("rejects invalid revision on second rack when first rack is valid", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "BAD"}, // uppercase
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision \"BAD\" for rack ID 2 is invalid").
						Validate(err)
				})

				// maxPlaceholderLen = max(minRevisionReservation=3, longest revision).
				// When multiple racks have different revision lengths the longest one
				// drives the check. If that makes the projected value > 63 runes, CREATE fails.
				It("rejects CREATE when the rack with the longest revision drives projected Pod label too long", func() {
					// 3 + 10 + 48 + 10 = 71.
					shortName := "xyz"
					cName = test.GetNamespacedName(shortName, clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: strings.Repeat("a", 48)},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"Pod label value would exceed the",
							"63-character DNS label limit",
							"revision placeholder = 48",
							"total = 71",
							"reduce by 8",
						).Validate(err)
				})
			})

			Context("positive", func() {
				// Table: valid rack revision strings accepted at CREATE when other fields are fixed
				// (single rack ID=1, dummy cluster, default namespace device path).
				// Covers DNS-1123–style revision rules that should pass: empty revision, lowercase short revision,
				// rack revision with only digits and alphanumeric rack revision.
				DescribeTable("accepts valid rack revision on CREATE",
					func(revision string) {
						aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
						aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
							Namespaces: []string{"test"},
							Racks:      []asdbv1.Rack{{ID: 1, Revision: revision}},
						}

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).To(Succeed())
					},
					Entry("empty revision", ""),
					Entry("1-char lowercase rack revision", "v"),
					Entry("2-char rack revision with only digits", "01"),
					Entry("3-char alphanumeric rack revision", "v1b"),
				)

				// CREATE admission projects label rune count: name + 10 (Aerospike) + revision + 10 (K8s) ≤ 63.
				DescribeTable("accepts CREATE when a rack revision keeps the projected Pod label value within limit",
					func(revision string) {
						cName = test.GetNamespacedName(threeCharClusterName, clusterNamespacedName.Namespace)
						aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)
						aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
							Namespaces: []string{"test"},
							Racks:      []asdbv1.Rack{{ID: 1, Revision: revision}},
						}

						err := envtests.K8sClient.Create(ctx, aeroCluster)
						Expect(err).ToNot(HaveOccurred())
					},

					// 3 + 10 + 9 + 10 = 32.
					Entry("revision longer than 3 chars when Pod label value projection stays within limit",
						"rev-alpha"),

					// 3 + 10 + 40 + 10 = 63.
					Entry("revision at projected Pod label boundary (40 chars)", strings.Repeat("a", 40)),
				)

				// Two racks: maxPlaceholderLen 40; 3+10+40+10=63.
				It("accepts multiple racks where the longest revision fits within the Pod label value limit", func() {
					shortName := "def"
					cName = test.GetNamespacedName(shortName, clusterNamespacedName.Namespace)
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: strings.Repeat("a", 40)},
						},
					}

					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())
				})
			})
		})

		// revisionUpdateStrategy.batchSize: any number of racks in AP; the rack rules of
		// rollingUpdateBatchSize once a namespace is strong-consistency.
		Context("spec.rackConfig.revisionUpdateStrategy", func() {
			DescribeTable("validates batchSize on CREATE",
				func(c revisionUpdateCase) {
					cName = uniqueNamespacedName("rackrev-update-create")
					expectWebhookResult(envtests.K8sClient.Create(ctx, revisionUpdateCluster(cName, &c)), c.errSubs)
				},
				Entry("accepts ScaleDownFirst batchSize on a single rack", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(2))},
					size:                   4, racks: 1, rf: 3,
				}),
				Entry("rejects batchSize on a single rack with a strong-consistency namespace", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(2))},
					size:                   3, racks: 1, rf: 2, sc: true,
					errSubs: []string{
						"can not use spec.rackConfig.revisionUpdateStrategy.batchSize when number of racks is less than two",
					},
				}),
				Entry("accepts batchSize on two racks with a strong-consistency namespace", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(2))},
					size:                   4, racks: 2, rf: 2, sc: true,
				}),
				Entry("rejects a negative batchSize", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(-1))},
					size:                   4, racks: 1, rf: 3,
					errSubs: []string{"can not use negative spec.rackConfig.revisionUpdateStrategy.batchSize"},
				}),
				Entry("rejects a batchSize above 100 percent", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromString("150%"))},
					size:                   4, racks: 1, rf: 3,
					errSubs: []string{"must not be greater than 100 percent"},
				}),
				// Unchanged: the ScaleDownFirst fallback still needs two or more racks.
				Entry("rejects rollingUpdateBatchSize on a single rack", revisionUpdateCase{
					rollingUpdateBatchSize: ptr.To(intstr.FromInt32(2)),
					size:                   4, racks: 1, rf: 3,
					errSubs: []string{
						"can not use spec.rackConfig.rollingUpdateBatchSize when number of racks is less than two",
					},
				}),
			)
		})
	})

	// Test update validation for rack revision
	Context("Update validation", func() {
		Context("spec.rackConfig (rack revision)", func() {
			Context("negative", func() {
				It("rejects a rack revision change along with an on-demand operation", func() {
					cName = uniqueNamespacedName("rackrev-operation")
					Expect(envtests.K8sClient.Create(
						ctx, revisionUpdateCluster(cName, &revisionUpdateCase{size: 4, racks: 2, rf: 2}),
					)).To(Succeed())
					seedClusterStatusFromSpec(ctx, cName)

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Operations = []asdbv1.OperationSpec{{Kind: asdbv1.OperationPodRestart, ID: "1"}}
					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					expectWebhookResult(
						envtests.K8sClient.Update(ctx, current),
						[]string{"cannot change Spec.Operations along with rack revision change"},
					)
				})

				It("rejects changes in rack Storage without changing rack Revision", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					rackSt := aeroCluster.Spec.Storage.DeepCopy()
					aeroCluster.Spec.Storage = asdbv1.AerospikeStorageSpec{}
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1", InputStorage: rackSt},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					r0 := &current.Spec.RackConfig.Racks[0]
					patchFirstPVStorageClassSpec(r0.InputStorage)

					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack storage config cannot be updated",
							"cannot change volumes",
						).
						Validate(err)
				})

				It("rejects update when rack Revision bumps to a revision"+
					"already recorded in status with different Storage", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					rackSt := aeroCluster.Spec.Storage.DeepCopy()
					aeroCluster.Spec.Storage = asdbv1.AerospikeStorageSpec{}
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1", InputStorage: rackSt},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
					base, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					statusSnap := base.DeepCopy()
					statusSnap.Status.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1, Revision: newRackRevision, Storage: *rackSt},
					}
					Expect(envtests.K8sClient.Status().Update(ctx, statusSnap)).To(Succeed())
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					sV2Conflict := rackSt.DeepCopy()
					patchFirstPVStorageClassSpec(sV2Conflict)

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					current.Spec.RackConfig.Racks[0].InputStorage = sV2Conflict
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"old rack with same revision v2 already exists with different storage",
						).
						Validate(err)
				})

				// Mirrors test/cluster/rack_revision_test.go:
				// "Should reject storage update validation bypass via revision bump and rollback".
				// 1) Bump rack revision and expand InputStorage (append volume) — allowed.
				// 2) Status records baseline v1 storage; spec rolls back to v1 but keeps expanded
				//    storage — must be rejected (it needs status row so validateRackUpdate can compare).
				It("rejects rollback of rack revision after storage expansion (revision bump bypass)", func() {
					// Dummy cluster is SC RF 2; size 3 so the bump clears the floor.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 3)
					rackSt := aeroCluster.Spec.Storage.DeepCopy()
					aeroCluster.Spec.Storage = asdbv1.AerospikeStorageSpec{}
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1", InputStorage: rackSt},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					r0 := &current.Spec.RackConfig.Racks[0]
					is := r0.InputStorage.DeepCopy()
					is.Volumes = append(is.Volumes, asdbv1.VolumeSpec{
						Name: "bypass-volume",
						Source: asdbv1.VolumeSource{
							PersistentVolume: &asdbv1.PersistentVolumeSpec{
								Size:         resource.MustParse("2Gi"),
								StorageClass: testutil.StorageClass,
								VolumeMode:   corev1.PersistentVolumeFilesystem,
							},
						},
						Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
							Path: "/opt/aerospike/bypass",
						},
					})
					r0.InputStorage = is
					r0.Revision = newRackRevision

					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed(),
						"revision bump with extra volume should be admitted")

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					// Record that revision v1 used baseline storage only (no bypass volume).
					statusSnap := current.DeepCopy()
					statusSnap.Status.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1, Revision: "v1", Storage: *rackSt},
					}
					Expect(envtests.K8sClient.Status().Update(ctx, statusSnap)).To(Succeed())

					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					// Roll back revision label to v1 while keeping expanded InputStorage
					current.Spec.RackConfig.Racks[0].Revision = "v1"
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"old rack with same revision v1 already exists with different storage",
						).
						Validate(err)
				})

				// On UPDATE, validate longest StatefulSet name + joiner + controller-revision budget.
				It("rejects UPDATE when the new revision makes the projected Pod label value too long", func() {
					// At CREATE: 20 + 10 + 3 + 10 = 43. On UPDATE, STS name = 20+3+42 = 65, label 65+1+10=76.
					clusterName20 := strings.Repeat("a", 20)
					cName = test.GetNamespacedName(clusterName20, clusterNamespacedName.Namespace)

					// Size 3 so the bump clears the rack revision availability floor.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 3)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = strings.Repeat("b", 42)
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred(), "UPDATE with oversized revision should be rejected")

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"would generate pod label value exceeding the",
							"63-character DNS label limit",
							"reduce by 13",
						).Validate(err)
				})

				// validateRackConfig (character validity) still runs on UPDATE.
				// An invalid character introduced via revision update must be caught
				// even though length bounds are only checked at CREATE.
				It("rejects UPDATE when revision is changed to have invalid characters", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					// Change revision to uppercase — caught by validateRackConfig on UPDATE.
					current.Spec.RackConfig.Racks[0].Revision = "V2"
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision \"V2\" for rack ID 1 is invalid",
							"must consist of lower case alphanumeric characters or '-'").
						Validate(err)
				})

				// Longest StatefulSet name among racks drives the UPDATE label check.
				It("rejects UPDATE when one rack's revision makes the Pod label value exceed the limit (multi-rack)", func() {
					// Same 65+1+10=76 as single-rack case; rack 2 is shorter.
					clusterName20 := strings.Repeat("b", 20)
					cName = test.GetNamespacedName(clusterName20, clusterNamespacedName.Namespace)

					// Size 3 so the bump clears the rack revision availability floor.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 3)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
						},
					}
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = strings.Repeat("c", 42)
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred(), "UPDATE with oversized revision on one rack should be rejected")

					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"would generate pod label value exceeding the",
							"63-character DNS label limit",
							"reduce by 13",
						).Validate(err)
				})

				// Rack revision change: spec-only; batch is sized against the first rack.
				It("rejects a revision bump on a single-node SC cluster", func() {
					cName = uniqueNamespacedName("rackrev-sc-single")
					// SC size 1 requires RF 1; the size-1 rule fires first.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 1)
					setNamespaceReplicationFactor(aeroCluster, 1)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							"no node would remain",
						).Validate(err)
				})

				It("rejects a revision bump on a single-node AP cluster", func() {
					cName = uniqueNamespacedName("rackrev-ap-single")
					aeroCluster := testCluster.CreateDummyAerospikeClusterWithRF(cName, 1, 2)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							"no node would remain",
						).Validate(err)
				})

				It("rejects a revision bump when an SC namespace is at replication-factor 1", func() {
					cName = uniqueNamespacedName("rackrev-sc-rf1")
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 3)
					setNamespaceReplicationFactor(aeroCluster, 1)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							`namespace "test" has replication-factor 1`,
						).Validate(err)
				})

				It("rejects a three-rack revision bump at full batch when survivors fall below RF", func() {
					cName = uniqueNamespacedName("rackrev-sc-floor")
					// [2,2,2]; 100% batch leaves 4, below RF 5.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 6)
					setNamespaceReplicationFactor(aeroCluster, 5)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							"2 of 6 nodes would go down",
							"leaving 4",
							`strong-consistency namespace "test"`,
							"replication-factor 5",
						).Validate(err)
				})

				// A migration spans many reconciles and status only catches up on success, so a
				// follow-up update that changes no revision must still be checked while pods
				// are being replaced. Admitting one leaves the reconciler rollback-looping on
				// unavailable partitions.
				It("rejects a pure scale-down while a rack revision migration is in flight", func() {
					cName = uniqueNamespacedName("rackrev-inflight-down")
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 6)
					setNamespaceReplicationFactor(aeroCluster, 3)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					// Seed the last reconciled state: all racks still at v1, size 6.
					base, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					statusSnap := base.DeepCopy()
					statusSnap.Status.Size = 6
					statusSnap.Status.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1, Revision: "v1"},
						{ID: 2, Revision: "v1"},
						{ID: 3, Revision: "v1"},
					}
					Expect(envtests.K8sClient.Status().Update(ctx, statusSnap)).To(Succeed())

					// [2,2,2]; 100% batch leaves 4, which clears RF 3, so the bump is admitted.
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

					// Rack 1 is now mid-migration (spec v2, status v1). Shrinking to 4 gives
					// [2,1,1], so the same 100% batch leaves only 2 — below RF 3.
					current, err = testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Size = 4
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							"2 of 4 nodes would go down",
							"leaving 2",
							`strong-consistency namespace "test"`,
							"replication-factor 3",
						).Validate(err)
				})

				It("rejects a two-rack revision bump at full batch when survivors are half the roster", func() {
					cName = uniqueNamespacedName("rackrev-sc-maj-2r")
					// [2,2]; 100% batch leaves 2 of 4, which is not a majority.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 4)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							"2 of 4 nodes would go down",
							"leaving 2",
							"majority",
						).Validate(err)
				})

				It("rejects a three-rack revision bump at full batch when survivors are half the roster", func() {
					cName = uniqueNamespacedName("rackrev-sc-maj-3r")
					// [2,1,1]; 100% batch leaves 2 of 4, which is not a majority.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 4)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).To(HaveOccurred())
					envtests.NewStatusErrorMatcher().
						WithMessageSubstrings(
							testutil.WebhookErrorPrefix,
							"rack revision change is not allowed",
							"2 of 4 nodes would go down",
							"leaving 2",
							"majority",
						).Validate(err)
				})
			})

			Context("positive", func() {
				It("allows update that changes rack InputStorage when rack Revision changes"+
					"and status does not imply a conflict", func() {
					// Dummy cluster is SC RF 2; size 3 so the bump clears the floor.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 3)
					s1 := aeroCluster.Spec.Storage.DeepCopy()
					aeroCluster.Spec.Storage = asdbv1.AerospikeStorageSpec{}
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1", InputStorage: s1},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())
					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					s2 := s1.DeepCopy()
					patchFirstPVStorageClassSpec(s2)
					current.Spec.RackConfig.Racks[0].InputStorage = s2
					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				// Create a valid cluster then update an unrelated field (size).
				// The webhook must not surface any CREATE-only naming error on UPDATE
				// because the CREATE-time projected label rune check is not re-run on every UPDATE.
				It("allows UPDATE without re-applying CREATE-only projected Pod label value checks", func() {
					aeroCluster := testCluster.CreateDummyAerospikeCluster(clusterNamespacedName, 2)
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, clusterNamespacedName)
					Expect(err).ToNot(HaveOccurred())

					// Change size — an otherwise valid update.
					current.Spec.Size = 3
					err = envtests.K8sClient.Update(ctx, current)
					// The webhook must not surface any CREATE-only naming error on UPDATE.
					Expect(err).ToNot(HaveOccurred())
				})

				// validateActualPodNames uses the longest real StatefulSet name and the
				// joiner + controller-revision rune model.
				It("allows UPDATE when revision grows but stays within the Pod label value model", func() {
					// "abc" + short STS; label << 63.
					cName = test.GetNamespacedName(threeCharClusterName, clusterNamespacedName.Namespace)
					// Size 3 so the bump clears the rack revision availability floor.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 3)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					err := envtests.K8sClient.Create(ctx, aeroCluster)
					Expect(err).ToNot(HaveOccurred())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = "rev-alpha"
					err = envtests.K8sClient.Update(ctx, current)
					Expect(err).ToNot(HaveOccurred(),
						"revision growth within the DNS label limit must be accepted")
				})

				It("allows UPDATE when one rack has zero pods under DistributeItems"+
					"(validateActualPodNames skips rackSize 0)", func() {
					cName = uniqueNamespacedName("actpod-zero-rack")
					// [1,1,1,0]: skip rack 4. Size 3 also clears the SC RF 2 floor.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 3)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
							{ID: 4, Revision: "v1"},
						},
					}

					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					// Only touch racks that actually have pods; rack 4 remains unused by the distribution.
					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					current.Spec.RackConfig.Racks[1].Revision = newRackRevision
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows a three-rack revision bump at full batch when survivors meet RF", func() {
					cName = uniqueNamespacedName("rackrev-sc-ok")
					// Same topology as the reject case; RF 3 so 4 survivors suffice.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 6)
					setNamespaceReplicationFactor(aeroCluster, 3)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows an AP revision bump even when survivors fall below RF", func() {
					cName = uniqueNamespacedName("rackrev-ap-floor")
					// AP has no RF floor; 4 of 6 survivors at RF 5 is allowed.
					aeroCluster := testCluster.CreateDummyAerospikeClusterWithRF(cName, 6, 5)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows a revision bump when an AP namespace is at replication-factor 1", func() {
					cName = uniqueNamespacedName("rackrev-ap-rf1")
					// AP RF 1 drains each leaving pod to the survivors before it is removed.
					aeroCluster := testCluster.CreateDummyAerospikeClusterWithRF(cName, 3, 1)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces: []string{"test"},
						Racks:      []asdbv1.Rack{{ID: 1, Revision: "v1"}},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows a resize that changes no rack revision", func() {
					cName = uniqueNamespacedName("rackrev-resize-only")
					// Resize-only is not a rack revision change.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 6)
					setNamespaceReplicationFactor(aeroCluster, 5)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Size = 9
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				// A populated status that agrees with spec means nothing is rolling, so the
				// gate must stay shut exactly as it does when status is empty.
				It("allows a resize when status agrees with the spec", func() {
					cName = uniqueNamespacedName("rackrev-status-settled")
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 12)
					setNamespaceReplicationFactor(aeroCluster, 5)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
							{ID: 3, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					base, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					statusSnap := base.DeepCopy()
					statusSnap.Status.Size = 12
					statusSnap.Status.RackConfig.Racks = []asdbv1.Rack{
						{ID: 1, Revision: "v1"},
						{ID: 2, Revision: "v1"},
						{ID: 3, Revision: "v1"},
					}
					Expect(envtests.K8sClient.Status().Update(ctx, statusSnap)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.Size = 6
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})

				It("allows adding a new rack that carries a revision", func() {
					cName = uniqueNamespacedName("rackrev-new-rack")
					// New rack with a revision is not a migration.
					aeroCluster := testCluster.CreateDummyAerospikeCluster(cName, 6)
					setNamespaceReplicationFactor(aeroCluster, 5)
					aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
						Namespaces:             []string{"test"},
						RollingUpdateBatchSize: ptr.To(intstr.FromString("100%")),
						Racks: []asdbv1.Rack{
							{ID: 1, Revision: "v1"},
							{ID: 2, Revision: "v1"},
						},
					}
					Expect(envtests.K8sClient.Create(ctx, aeroCluster)).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks = append(
						current.Spec.RackConfig.Racks, asdbv1.Rack{ID: 3, Revision: newRackRevision},
					)
					Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())
				})
			})
		})

		Context("spec.rackConfig.revisionUpdateStrategy", func() {
			DescribeTable("validates a revision bump on rack 1",
				func(c revisionUpdateCase) {
					cName = uniqueNamespacedName("rackrev-update-bump")
					Expect(envtests.K8sClient.Create(ctx, revisionUpdateCluster(cName, &c))).To(Succeed())

					current, err := testCluster.GetCluster(envtests.K8sClient, ctx, cName)
					Expect(err).ToNot(HaveOccurred())

					current.Spec.RackConfig.Racks[0].Revision = newRackRevision
					expectWebhookResult(envtests.K8sClient.Update(ctx, current), c.errSubs)
				},
				Entry("rejects ScaleUpFirst when an SC namespace is at replication-factor 1", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{Type: asdbv1.RevisionUpdateScaleUpFirst},
					size:                   3, racks: 1, rf: 1, sc: true,
					errSubs: []string{"rack revision change is not allowed", `namespace "test" has replication-factor 1`},
				}),
				Entry("allows an AP batch reaching replication-factor on a single rack", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(2))},
					size:                   4, racks: 1, rf: 2,
				}),
				Entry("allows an AP batch with ScaleUpFirst on a single rack", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{
						Type: asdbv1.RevisionUpdateScaleUpFirst, BatchSize: ptr.To(intstr.FromInt32(2)),
					},
					size: 4, racks: 1, rf: 2,
				}),
				Entry("allows an AP batch when the namespace is not rack-aware", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(2))},
					size:                   4, racks: 2, rf: 2, notRackAware: true,
				}),
				Entry("allows an AP batch with replication-factor 1", revisionUpdateCase{
					revisionUpdateStrategy: &asdbv1.RevisionUpdateStrategy{BatchSize: ptr.To(intstr.FromInt32(2))},
					size:                   4, racks: 2, rf: 1,
				}),
			)
		})
	})
})

// revisionUpdateCase is one cluster for the spec.rackConfig.revisionUpdateStrategy checks.
// No errSubs means the webhook must accept it.
type revisionUpdateCase struct {
	revisionUpdateStrategy *asdbv1.RevisionUpdateStrategy
	rollingUpdateBatchSize *intstr.IntOrString
	errSubs                []string
	rf                     int
	racks                  int
	size                   int32
	sc                     bool
	notRackAware           bool
}

// revisionUpdateCluster builds the case's cluster with every rack at revision v1. Its one
// namespace, "test", is AP unless c.sc, and rack-aware unless c.notRackAware.
func revisionUpdateCluster(cName types.NamespacedName, c *revisionUpdateCase) *asdbv1.AerospikeCluster {
	var aeroCluster *asdbv1.AerospikeCluster
	if c.sc {
		aeroCluster = testCluster.CreateDummyAerospikeCluster(cName, c.size)
		setNamespaceReplicationFactor(aeroCluster, c.rf)
	} else {
		aeroCluster = testCluster.CreateDummyAerospikeClusterWithRF(cName, c.size, c.rf)
	}

	racks := make([]asdbv1.Rack, c.racks)
	for idx := range racks {
		racks[idx] = asdbv1.Rack{ID: idx + 1, Revision: "v1"}
	}

	aeroCluster.Spec.RackConfig = asdbv1.RackConfig{
		Racks:                  racks,
		RevisionUpdateStrategy: c.revisionUpdateStrategy,
		RollingUpdateBatchSize: c.rollingUpdateBatchSize,
	}

	if !c.notRackAware {
		aeroCluster.Spec.RackConfig.Namespaces = []string{"test"}
	}

	return aeroCluster
}

// expectWebhookResult expects err to be nil when errSubs is empty, and otherwise a webhook
// rejection containing every substring.
func expectWebhookResult(err error, errSubs []string) {
	GinkgoHelper()

	if len(errSubs) == 0 {
		Expect(err).ToNot(HaveOccurred())
		return
	}

	Expect(err).To(HaveOccurred())
	envtests.NewStatusErrorMatcher().
		WithMessageSubstrings(append([]string{testutil.WebhookErrorPrefix}, errSubs...)...).
		Validate(err)
}
