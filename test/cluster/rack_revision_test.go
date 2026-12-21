package cluster

import (
	goctx "context"
	"fmt"
	"math"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	lib "github.com/aerospike/aerospike-management-lib"
)

var _ = Describe(
	"RackRevision", func() {
		ctx := goctx.TODO()

		Context(
			"When doing valid operations", func() {
				Context(
					"When using rack revision for storage updates", func() {
						clusterName := fmt.Sprintf("rack-revision-%d", GinkgoParallelProcess())
						clusterNamespacedName := test.GetNamespacedName(clusterName, namespace)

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

						It(
							"Should successfully migrate rack from no revision to v1 along with storage update",
							func() {
								testRackRevisionChangeWithStorageUpdate(k8sClient, ctx, clusterNamespacedName, "", versionV1, "")
							},
						)

						It(
							"Should successfully migrate rack from v1 to v2 revision with storage update", func() {
								testRackRevisionChangeWithStorageUpdate(k8sClient, ctx, clusterNamespacedName, versionV1, versionV2, "")
							},
						)

						It(
							"Should handle rack revision batching correctly", func() {
								By("Creating cluster with custom batch size")

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								aeroCluster.Spec.RackConfig.RollingUpdateBatchSize = &intstr.IntOrString{IntVal: 2}
								aeroCluster.Spec.RackConfig.Namespaces = []string{"test"}
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								err := validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								_ = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								By("Validating batch-wise migration from v1 to v2")
								Expect(isBatchRestart(ctx, aeroCluster)).To(BeTrue())

								err = waitForAerospikeCluster(
									k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
									getTimeout(aeroCluster.Spec.Size),
									[]asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterCompleted},
								)
								Expect(err).ToNot(HaveOccurred())

								// Validate final state
								err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								// Ensure v1 revision resources are cleaned up
								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
						)

						// AP only: SC rejects a batch on a single rack. A single rack has no copy in
						// another rack, and a batch of replication-factor pods can hold every copy of
						// some records, so only the migration wait before each batch is removed keeps
						// the data.
						DescribeTable(
							"Should keep every record on a single rack with revisionUpdateStrategy.batchSize",
							func(rf int) {
								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 4)
								aeroCluster.Spec.RackConfig.Racks = aeroCluster.Spec.RackConfig.Racks[:1]
								aeroCluster.Spec.RackConfig.Namespaces = []string{"test"}
								aeroCluster.Spec.RackConfig.RevisionUpdateStrategy = &asdbv1.RevisionUpdateStrategy{
									BatchSize: &intstr.IntOrString{IntVal: 2},
								}
								aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
									getNonSCNamespaceConfigWithRF("test", "/test/dev/xvdf", rf),
								}

								minLive, maxLive := changeRackRevisionKeepingRecords(ctx, aeroCluster)
								Expect(minLive).To(BeNumerically(">=", 2), "the rack went below spec.size - batch")
								Expect(maxLive).To(BeNumerically("<=", 4), "the rack went above spec.size")
							},
							Entry("with replication-factor 2, equal to the batch", 2),
							Entry("with replication-factor 1", 1),
						)

						It(
							"Should handle external StatefulSet deletion gracefully", func() {
								By("Creating cluster and triggering migration")

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
									getNonSCNamespaceConfig("test", "/test/dev/xvdf"),
								}
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								_ = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								Eventually(func() bool {
									return checkBothRevisionsExist(k8sClient, ctx, clusterNamespacedName, versionV1, versionV2)
								}, 10*time.Minute, 10*time.Second).Should(BeTrue())

								// Manually delete old StatefulSet
								By("Manually deleting old StatefulSet during migration")

								err := deleteStatefulSet(k8sClient, ctx, clusterNamespacedName, versionV1, 1)
								Expect(err).ToNot(HaveOccurred())

								err = waitForAerospikeCluster(
									k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
									getTimeout(aeroCluster.Spec.Size),
									[]asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterCompleted},
								)
								Expect(err).ToNot(HaveOccurred())

								// Validate final state
								err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())
							},
						)

						DescribeTable(
							"Should handle cluster size reduction during migration",
							func(strategy asdbv1.RevisionUpdateStrategyType) {
								By("Creating cluster and starting migration")

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								aeroCluster.Spec.RackConfig.RevisionUpdateStrategy = &asdbv1.RevisionUpdateStrategy{Type: strategy}
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								By("Changing rack revision to trigger migration")

								updatedCluster := changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								Eventually(func() bool {
									return checkBothRevisionsExist(k8sClient, ctx, clusterNamespacedName, versionV1, versionV2)
								}, 10*time.Minute, 10*time.Second).Should(BeTrue())

								// Shrink to 4, giving [2,2]. The migrating rack keeps 2 pods, so the
								// surviving nodes still satisfy the namespace replication-factor while
								// the old revision drains.
								updatedCluster.Spec.Size = 4

								err := updateCluster(k8sClient, ctx, updatedCluster)
								Expect(err).ToNot(HaveOccurred())

								// Validate final state
								err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								// Ensure v1 revision resources are cleaned up
								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
							Entry("with ScaleDownFirst", asdbv1.RevisionUpdateScaleDownFirst),
							Entry("with ScaleUpFirst", asdbv1.RevisionUpdateScaleUpFirst),
						)

						It(
							"Should stuck at old revision failed pods during rack revision migration, "+
								"and recover when maxIgnorablePods is set", func() {
								By("Creating cluster and triggering migration")

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								podName := clusterName + "-1-v1-0"
								err := markPodAsFailed(ctx, k8sClient, podName, clusterNamespacedName.Namespace)
								Expect(err).ToNot(HaveOccurred())

								By("Changing rack revision to v2")

								aeroCluster = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								err = waitForAerospikeCluster(
									k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
									2*time.Minute,
									[]asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterInProgress,
										asdbv1.AerospikeClusterError})
								Expect(err).To(HaveOccurred())

								By("Verifying phase is Error and the new-revision StatefulSet never scales above 0")

								blockedCluster, gErr := getCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(gErr).ToNot(HaveOccurred())
								Expect(blockedCluster.Status.Phase).To(Equal(asdbv1.AerospikeClusterError),
									"migration must be blocked in Error, not left stuck in InProgress")

								newRevSTSName := GetNamespacedNameForSTS(blockedCluster, utils.GetRackIdentifier(1, versionV2))
								newRevSTS := &appsv1.StatefulSet{}

								stsErr := k8sClient.Get(ctx, newRevSTSName, newRevSTS)
								if stsErr == nil {
									Expect(ptr.Deref(newRevSTS.Spec.Replicas, 0)).To(BeNumerically("==", 0),
										"new-revision StatefulSet must not scale up while the old-revision pod blocks migration")
								} else {
									Expect(k8serrors.IsNotFound(stsErr)).To(BeTrue(),
										"unexpected error fetching new-revision StatefulSet")
								}

								By("Setting maxIgnorablePods to 1")

								maxIgnorable := intstr.FromInt32(1)
								aeroCluster.Spec.RackConfig.MaxIgnorablePods = &maxIgnorable

								By("Verifying cluster eventually reaches Completed")

								// Native StatefulSet pod recreation while the new-revision rack
								// finishes coming up can legitimately cause extra Error/InProgress
								// blips unrelated to the maxIgnorablePods fix, so only the terminal
								// state is asserted here — the Error starting point was already
								// confirmed above via blockedCluster.Status.Phase.
								Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								// Validate final state
								err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								// Ensure v1 revision resources are cleaned up
								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
						)

						It(
							"Should recover new revision failed pods automatically via failed pod handling, "+
								"and ignore old revision failed pods through maxIgnorablePods",
							func() {
								By("Creating cluster and triggering migration")

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								maxIgnorable := intstr.FromInt32(1)
								aeroCluster.Spec.RackConfig.MaxIgnorablePods = &maxIgnorable
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								v1PodName := clusterName + "-1-v1-0"
								err := markPodAsFailed(ctx, k8sClient, v1PodName, clusterNamespacedName.Namespace)
								Expect(err).ToNot(HaveOccurred())

								By("Changing rack revision to v2")

								aeroCluster = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								// Both rack revision StatefulSets should exist during migration
								Eventually(func() bool {
									return checkBothRevisionsExist(k8sClient, ctx, clusterNamespacedName, versionV1, versionV2)
								}, 10*time.Minute, 10*time.Second).Should(BeTrue())

								v2PodName := clusterName + "-1-v2-0"
								err = markPodAsFailed(ctx, k8sClient, v2PodName, clusterNamespacedName.Namespace)
								Expect(err).ToNot(HaveOccurred())

								By("v2 revision pod should recover automatically via failed pod handling")

								err = waitForAerospikeCluster(
									k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
									getTimeout(aeroCluster.Spec.Size),
									[]asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterCompleted},
								)
								Expect(err).ToNot(HaveOccurred())

								// Validate final state
								err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								// Ensure v1 revision resources are cleaned up
								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
						)

						// Rack-revision teardown of the old revision removes PVCs based on per-rack InputStorage
						// cascade-delete policy, not DeleteLocalStorageOnPodRecovery (failed-pod recovery path).
						DescribeTable(
							"failed pod PVCs after rack revision: per-rack InputStorage InputCascadeDelete policy",
							func(inputCascadeDelete bool, createBy string, expectPVCDeleted bool) {
								By(createBy)

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								for idx := range aeroCluster.Spec.RackConfig.Racks {
									st := lib.DeepCopy(&aeroCluster.Spec.Storage).(*asdbv1.AerospikeStorageSpec)
									// Fixed: rack revision does not consult this flag for old-revision PVC teardown.
									st.DeleteLocalStorageOnPodRecovery = ptr.To(false)

									st.LocalStorageClasses = []string{storageClass}
									if inputCascadeDelete {
										st.BlockVolumePolicy.InputCascadeDelete = &cascadeDeleteTrue
										st.FileSystemVolumePolicy.InputCascadeDelete = &cascadeDeleteTrue
									}

									aeroCluster.Spec.RackConfig.Racks[idx].InputStorage = st
								}

								maxIgnorable := intstr.FromInt32(2)
								aeroCluster.Spec.RackConfig.MaxIgnorablePods = &maxIgnorable

								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								podName := clusterName + "-1-v1-0"
								oldPVC, err := getPVCClaimUIDsForPod(ctx, k8sClient, podName, clusterNamespacedName.Namespace)
								Expect(err).ToNot(HaveOccurred())
								Expect(oldPVC).ToNot(BeEmpty())

								Expect(markPodAsFailed(ctx, k8sClient, podName, clusterNamespacedName.Namespace)).ToNot(HaveOccurred())

								By("Changing rack revision to v2")

								aeroCluster = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								err = waitForAerospikeCluster(
									k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
									getTimeout(aeroCluster.Spec.Size),
									[]asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterCompleted},
								)
								Expect(err).ToNot(HaveOccurred())

								err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())

								Expect(validatePVCDeletion(ctx, oldPVC, expectPVCDeleted)).ToNot(HaveOccurred())
							},
							Entry(
								"Should keep failed pod PVCs after rack revision when per-rack InputStorage "+
									"InputCascadeDelete is disabled (default)",
								false,
								"Creating cluster with per-rack InputStorage (no InputCascadeDelete on volume policies)",
								false,
							),
							Entry(
								"Should delete failed pod PVCs after rack revision when per-rack InputStorage "+
									"enables InputCascadeDelete on block and filesystem volume policies "+
									"(old-revision teardown removes PVCs per cascade policy)",
								true,
								"Creating cluster with per-rack InputStorage (InputCascadeDelete enabled)",
								true,
							),
							Serial,
						)

						It(
							"Should block migration when old-revision pod has crashing sidecar and "+
								"IgnoreSidecarFailure is false, and unblock when flag is set to true",
							func() {
								By("Creating cluster with signal-controlled sidecar and versionV1 revision")

								aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 6)
								aeroCluster.Spec.PodSpec.Sidecars = []corev1.Container{signalControlledSidecar()}
								aeroCluster.Spec.Storage.Volumes = append(
									aeroCluster.Spec.Storage.Volumes, signalVolumeForSidecar(),
								)
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								oldRevisionPodName := clusterName + "-1-v1-0"

								By("Failing sidecar on old-revision pod-0 via signal file")
								Expect(failPodSidecar(namespace, oldRevisionPodName)).ToNot(HaveOccurred())

								By("Waiting for old-revision pod to have crashing sidecar")

								oldRevisionPodNN := types.NamespacedName{
									Name:      oldRevisionPodName,
									Namespace: namespace,
								}

								Eventually(func() bool {
									pod := &corev1.Pod{}
									if err := k8sClient.Get(ctx, oldRevisionPodNN, pod); err != nil {
										return false
									}

									return podHasCrashingSidecar(pod)
								}, 2*time.Minute, 5*time.Second).Should(BeTrue(),
									"old-revision pod should have crashing sidecar after signal")

								By("Triggering rack revision change to v2 with IgnoreSidecarFailure=false (default)")

								aeroCluster = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								By("Verifying cluster transitions to Error — checkRackPodsHealthy detects " +
									"crashed sidecar on old-revision pod")
								Expect(waitForClusterPhase(k8sClient, ctx, clusterNamespacedName,
									asdbv1.AerospikeClusterError)).ToNot(HaveOccurred())

								By("Setting IgnoreSidecarFailure=true to unblock migration")

								aeroCluster.Spec.IgnoreSidecarFailure = ptr.To(true)
								Expect(updateCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								By("Verifying migration completes and old-revision resources are cleaned up")

								err := validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
						)
					},
				)

				Context(
					"When using the ScaleUpFirst revision update strategy", func() {
						clusterName := fmt.Sprintf("rack-revision-suf-%d", GinkgoParallelProcess())
						clusterNamespacedName := test.GetNamespacedName(clusterName, namespace)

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

						It(
							"Should successfully migrate rack from v1 to v2 revision with storage update", func() {
								testRackRevisionChangeWithStorageUpdate(
									k8sClient, ctx, clusterNamespacedName, versionV1, versionV2,
									asdbv1.RevisionUpdateScaleUpFirst,
								)
							},
						)

						// Size 4 over 2 racks is [2,2]; only rack 1 changes revision, so the surge is
						// that rack's batch.
						DescribeTable(
							"Should never run below spec.size or above spec.size plus the batch",
							func(batch *intstr.IntOrString, maxSurge int) {
								aeroCluster := createScaleUpFirstCluster(clusterNamespacedName, 4)
								aeroCluster.Spec.RackConfig.RevisionUpdateStrategy.BatchSize = batch
								// Ignored by ScaleUpFirst: only revisionUpdateStrategy.batchSize sizes its steps.
								aeroCluster.Spec.RackConfig.RollingUpdateBatchSize = &intstr.IntOrString{IntVal: 2}
								aeroCluster.Spec.RackConfig.Namespaces = []string{"test"}
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								_ = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								minLive, maxLive := trackLiveReplicasUntilCompleted(ctx, aeroCluster)
								Expect(minLive).To(BeNumerically(">=", 4), "the rack went below spec.size")
								Expect(maxLive).To(BeNumerically("<=", 4+maxSurge), "the rack went above spec.size + batch")

								err := validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
							Entry("with batchSize unset", nil, 1),
							Entry("with batchSize 2", &intstr.IntOrString{IntVal: 2}, 2),
						)

						// The old pods hold the only copy of the data (AP replication-factor 1, or the
						// only node). ScaleUpFirst must migrate it before the old pod leaves. SC
						// replication-factor 1 is rejected by the webhook for both strategies.
						DescribeTable(
							"Should keep every record when the old pods hold the only copy of the data",
							func(size int32, racks int) {
								aeroCluster := createScaleUpFirstCluster(clusterNamespacedName, size)
								aeroCluster.Spec.RackConfig.Racks = aeroCluster.Spec.RackConfig.Racks[:racks]
								aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
									getNonSCNamespaceConfigWithRF("test", "/test/dev/xvdf", 1),
								}

								minLive, _ := changeRackRevisionKeepingRecords(ctx, aeroCluster)
								Expect(minLive).To(BeNumerically(">=", size), "the rack went below spec.size")
							},
							Entry("with replication-factor 1 in AP", int32(2), 2),
							Entry("with a size-1 cluster", int32(1), 1),
						)

						It(
							"Should finish the migration after switching to ScaleDownFirst mid-flight", func() {
								aeroCluster := createScaleUpFirstCluster(clusterNamespacedName, 6)
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								updatedCluster := changeRackRevision(k8sClient, ctx, clusterNamespacedName)

								Eventually(func() bool {
									return checkBothRevisionsExist(k8sClient, ctx, clusterNamespacedName, versionV1, versionV2)
								}, 10*time.Minute, 10*time.Second).Should(BeTrue())

								updatedCluster.Spec.RackConfig.RevisionUpdateStrategy = &asdbv1.RevisionUpdateStrategy{
									Type: asdbv1.RevisionUpdateScaleDownFirst,
								}
								Expect(updateCluster(k8sClient, ctx, updatedCluster)).ToNot(HaveOccurred())

								err := validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
						)

						It(
							"Should keep the old revision while the new pod cannot be scheduled, "+
								"and recover once the spec is fixed", func() {
								aeroCluster := createScaleUpFirstCluster(clusterNamespacedName, 4)
								aeroCluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace] = []interface{}{
									getNonSCNamespaceConfig("test", "/test/dev/xvdf"),
								}
								Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

								By("Changing rack revision to v2 with pods that cannot be scheduled")

								updatedCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								updatedCluster.Spec.RackConfig.Racks[0].Revision = versionV2
								updatedCluster.Spec.RackConfig.Racks[0].InputPodSpec = &asdbv1.RackPodSpec{
									SchedulingPolicy: asdbv1.SchedulingPolicy{
										NodeSelector: map[string]string{"aerospike.com/no-such-node": "true"},
									},
								}
								Expect(updateClusterWithNoWait(k8sClient, ctx, updatedCluster)).ToNot(HaveOccurred())

								Consistently(func() int32 {
									return revisionReplicas(aeroCluster, 1, versionV1)
								}, 2*time.Minute, 10*time.Second).Should(Equal(int32(2)))

								By("Fixing the new revision")

								updatedCluster, err = getCluster(k8sClient, ctx, clusterNamespacedName)
								Expect(err).ToNot(HaveOccurred())

								updatedCluster.Spec.RackConfig.Racks[0].InputPodSpec = nil
								Expect(updateCluster(k8sClient, ctx, updatedCluster)).ToNot(HaveOccurred())

								err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
								Expect(err).ToNot(HaveOccurred())
							},
						)
					},
				)
			},
		)
		Context(
			"When doing invalid operations", func() {
				clusterName := fmt.Sprintf("rack-revision-validation-%d", GinkgoParallelProcess())
				clusterNamespacedName := test.GetNamespacedName(clusterName, namespace)

				BeforeEach(
					func() {
						// Size 3 over 2 racks keeps 2 nodes up during the first revision
						// bump, clearing the rack revision availability floor for SC RF 2.
						aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, 3)
						Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())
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

				It(
					"Should reject more than 2 concurrent rack revisions", func() {
						By("Attempting to create more than 2 concurrent revisions for a rack")

						aeroCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
						Expect(err).ToNot(HaveOccurred())

						aeroCluster.Spec.RackConfig.Racks[0].Revision = versionV2

						Expect(updateClusterWithNoWait(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

						aeroCluster.Spec.RackConfig.Racks[0].Revision = "v3"

						Expect(updateClusterWithNoWait(k8sClient, ctx, aeroCluster)).To(HaveOccurred())
					},
				)
			},
		)
	},
)

func testRackRevisionChangeWithStorageUpdate(
	k8sClient client.Client, ctx goctx.Context, clusterNamespacedName types.NamespacedName,
	fromRevision, toRevision string, strategy asdbv1.RevisionUpdateStrategyType,
) {
	By("Creating cluster with initial storage configuration")

	aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, fromRevision, 6)
	aeroCluster.Spec.RackConfig.RevisionUpdateStrategy = &asdbv1.RevisionUpdateStrategy{Type: strategy}
	Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

	// Validate initial deployment
	err := validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	// Validate initial StatefulSets are created with fromRevision revision
	err = validateRackRevisionStatefulSets(k8sClient, ctx, clusterNamespacedName, fromRevision, 2)
	Expect(err).ToNot(HaveOccurred())

	By(fmt.Sprintf("Updating storage configuration with new %s rack revision", toRevision))

	updatedCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	// Update storage with new revision
	for idx := range updatedCluster.Spec.RackConfig.Racks {
		rack := &updatedCluster.Spec.RackConfig.Racks[idx]
		rack.Revision = toRevision

		// Add new storage volume to simulate storage update
		rack.Storage.Volumes = append(rack.Storage.Volumes, asdbv1.VolumeSpec{
			Name: "new-volume",
			Source: asdbv1.VolumeSource{
				PersistentVolume: &asdbv1.PersistentVolumeSpec{
					Size:         resource.MustParse("1Gi"),
					StorageClass: storageClass,
					VolumeMode:   corev1.PersistentVolumeFilesystem,
				},
			},
			Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
				Path: "/opt/aerospike/data2",
			},
		},
		)
	}

	Expect(updateClusterWithNoWait(k8sClient, ctx, updatedCluster)).ToNot(HaveOccurred())

	By(fmt.Sprintf("Validating gradual migration from %s to %s", fromRevision, toRevision))

	validateCondition(
		ctx, clusterNamespacedName,
		asdbv1.AerospikeClusterConditionRackRevisionRollingOut,
		asdbv1.AerospikeClusterReasonRackRevisionRollingOut, toRevision,
	)

	// Both rack revision StatefulSets should exist during migration
	Eventually(func() bool {
		return checkBothRevisionsExist(k8sClient, ctx, clusterNamespacedName, fromRevision, toRevision)
	}, 10*time.Minute, 10*time.Second).Should(BeTrue())

	By("Scale conditions must stay at rest for the whole migration")

	Consistently(func() bool {
		for _, condType := range []asdbv1.AerospikeClusterConditionType{
			asdbv1.AerospikeClusterConditionScalingUp,
			asdbv1.AerospikeClusterConditionScalingDown,
		} {
			cond, getErr := getCondition(ctx, clusterNamespacedName, condType)
			if getErr != nil || cond == nil || cond.Status != metav1.ConditionFalse {
				return false
			}
		}

		return true
	}, 1*time.Minute, 5*time.Second).Should(BeTrue(),
		"a scale condition went True during a rack revision migration")

	By("Waiting for the migration to complete")

	err = waitForAerospikeCluster(
		k8sClient, ctx, aeroCluster, int(aeroCluster.Spec.Size), retryInterval,
		getTimeout(aeroCluster.Spec.Size),
		[]asdbv1.AerospikeClusterPhase{asdbv1.AerospikeClusterCompleted},
	)
	Expect(err).ToNot(HaveOccurred())

	// Validate final state
	err = validateRackEnabledCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	// Ensure fromRevision revision resources are cleaned up
	err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1, 2}, fromRevision)
	Expect(err).ToNot(HaveOccurred())
}

func createDummyClusterWithRackRevision(
	clusterNamespacedName types.NamespacedName, revision string, size int32,
) *asdbv1.AerospikeCluster {
	aeroCluster := createDummyAerospikeCluster(clusterNamespacedName, size)

	racks := []asdbv1.Rack{
		{ID: 1, Revision: revision},
		{ID: 2, Revision: revision},
	}

	rackConf := asdbv1.RackConfig{
		Racks: racks,
	}

	aeroCluster.Spec.RackConfig = rackConf

	return aeroCluster
}

// changeRackRevisionKeepingRecords deploys aeroCluster, loads records into namespace "test",
// moves rack 1 from v1 to v2 and checks that every record survives. It returns the fewest
// and most live pods seen during the change.
func changeRackRevisionKeepingRecords(
	ctx goctx.Context, aeroCluster *asdbv1.AerospikeCluster,
) (minLive, maxLive int32) {
	GinkgoHelper()

	const records = 300

	clusterNamespacedName := test.GetNamespacedName(aeroCluster.Name, aeroCluster.Namespace)
	Expect(DeployCluster(k8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())

	// The data helpers connect through status.pods, so read the cluster back.
	deployed, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())
	Expect(LoadBulkDataInCluster(deployed, k8sClient, "test", records)).ToNot(HaveOccurred())

	_ = changeRackRevision(k8sClient, ctx, clusterNamespacedName)

	minLive, maxLive = trackLiveReplicasUntilCompleted(ctx, aeroCluster)

	err = validateRackRevisionCleanup(k8sClient, ctx, aeroCluster, []int{1}, versionV1)
	Expect(err).ToNot(HaveOccurred())

	migrated, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	found, err := CheckBulkDataInCluster(migrated, k8sClient, "test", records)
	Expect(err).ToNot(HaveOccurred())
	Expect(found).To(Equal(records), "records lost during the revision change")

	return minLive, maxLive
}

// createScaleUpFirstCluster is createDummyClusterWithRackRevision at v1 with the ScaleUpFirst
// revision update strategy.
func createScaleUpFirstCluster(clusterNamespacedName types.NamespacedName, size int32) *asdbv1.AerospikeCluster {
	aeroCluster := createDummyClusterWithRackRevision(clusterNamespacedName, versionV1, size)
	aeroCluster.Spec.RackConfig.RevisionUpdateStrategy = &asdbv1.RevisionUpdateStrategy{
		Type: asdbv1.RevisionUpdateScaleUpFirst,
	}

	return aeroCluster
}

// revisionReplicas is .spec.replicas of one rack revision's StatefulSet, or 0 when it is gone.
// Other API errors are retried, then fail the test: read as 0 they would look like a scale-down.
func revisionReplicas(aeroCluster *asdbv1.AerospikeCluster, rackID int, revision string) int32 {
	var sts *appsv1.StatefulSet

	err := retry.OnError(wait.Backoff{Steps: 5, Duration: time.Second, Factor: 2},
		func(err error) bool { return !k8serrors.IsNotFound(err) },
		func() (err error) {
			sts, err = getSTSFromRackID(aeroCluster, rackID, revision)
			return err
		},
	)
	if k8serrors.IsNotFound(err) {
		return 0
	}

	ExpectWithOffset(1, err).ToNot(HaveOccurred())

	return ptr.Deref(sts.Spec.Replicas, 0)
}

// trackLiveReplicasUntilCompleted samples the cluster's pod count (its StatefulSets' replicas)
// until rack 1 has left revision v1, and returns the lowest and highest counts seen.
func trackLiveReplicasUntilCompleted(ctx goctx.Context, aeroCluster *asdbv1.AerospikeCluster) (minLive, maxLive int32) {
	minLive = math.MaxInt32

	Eventually(func() bool {
		if stsList, err := getSTSList(aeroCluster, k8sClient); err == nil {
			var live int32
			for idx := range stsList.Items {
				live += ptr.Deref(stsList.Items[idx].Spec.Replicas, 0)
			}

			minLive, maxLive = min(minLive, live), max(maxLive, live)
		}

		cluster, err := getCluster(k8sClient, ctx, utils.GetNamespacedName(aeroCluster))

		return err == nil && cluster.Status.Phase == asdbv1.AerospikeClusterCompleted &&
			revisionReplicas(aeroCluster, 1, versionV1) == 0
	}, 20*time.Minute, 2*time.Second).Should(BeTrue())

	return minLive, maxLive
}

func validateRackRevisionStatefulSets(
	k8sClient client.Client, ctx goctx.Context, clusterNamespacedName types.NamespacedName,
	revision string, expectedCount int,
) error {
	stsList := &appsv1.StatefulSetList{}
	labelSelector := labels.SelectorFromSet(utils.LabelsForAerospikeCluster(clusterNamespacedName.Name))
	listOps := &client.ListOptions{
		Namespace:     clusterNamespacedName.Namespace,
		LabelSelector: labelSelector,
	}

	if err := k8sClient.List(ctx, stsList, listOps); err != nil {
		return err
	}

	var revisionCount int

	for idx := range stsList.Items {
		rackRevision, exists := stsList.Items[idx].Labels[asdbv1.AerospikeRackRevisionLabel]

		if revision == "" && !exists {
			revisionCount++
		}

		if exists && rackRevision == revision {
			revisionCount++
		}
	}

	if revisionCount != expectedCount {
		return fmt.Errorf("expected %d StatefulSets with revision %s, found %d", expectedCount, revision, revisionCount)
	}

	return nil
}

func checkBothRevisionsExist(
	k8sClient client.Client, ctx goctx.Context, clusterNamespacedName types.NamespacedName, oldRevision,
	newRevision string,
) bool {
	if oldRevision == newRevision {
		pkgLog.Info(fmt.Sprintf("old revision: %s is the same as new revision: %s", oldRevision, newRevision))
		return false
	}

	stsList := &appsv1.StatefulSetList{}
	labelSelector := labels.SelectorFromSet(utils.LabelsForAerospikeCluster(clusterNamespacedName.Name))
	listOps := &client.ListOptions{
		Namespace:     clusterNamespacedName.Namespace,
		LabelSelector: labelSelector,
	}

	if err := k8sClient.List(ctx, stsList, listOps); err != nil {
		return false
	}

	var oldExists, newExists bool

	for idx := range stsList.Items {
		rackRevision, exists := stsList.Items[idx].Labels[asdbv1.AerospikeRackRevisionLabel]
		if exists {
			if rackRevision == oldRevision {
				oldExists = true
			}

			if rackRevision == newRevision && stsList.Items[idx].Status.ReadyReplicas > 1 {
				newExists = true
			}
		} else {
			if oldRevision == "" {
				oldExists = true
			}

			if newRevision == "" {
				newExists = true
			}
		}
	}

	return oldExists && newExists
}

func validateRackRevisionCleanup(
	k8sClient client.Client, ctx goctx.Context, aeroCluster *asdbv1.AerospikeCluster,
	rackIDs []int, cleanedRevision string,
) error {
	for _, rackID := range rackIDs {
		oldResourceNsNm := GetNamespacedNameForSTS(aeroCluster, utils.GetRackIdentifier(rackID, cleanedRevision))

		oldSts := &appsv1.StatefulSet{}
		nsNm := types.NamespacedName{Namespace: oldResourceNsNm.Namespace, Name: oldResourceNsNm.Name}

		if err := k8sClient.Get(ctx, nsNm, oldSts); err == nil {
			return fmt.Errorf("StatefulSet with revision %s still exists after cleanup: %s", cleanedRevision, nsNm.Name)
		}

		cm := &corev1.ConfigMap{}

		if err := k8sClient.Get(ctx, nsNm, cm); err == nil {
			return fmt.Errorf("ConfigMap with revision %s still exists after cleanup: %s", cleanedRevision, nsNm.Name)
		}
	}

	return nil
}

func deleteStatefulSet(
	k8sClient client.Client, ctx goctx.Context, clusterNamespacedName types.NamespacedName,
	revision string, rackID int,
) error {
	stsName := fmt.Sprintf("%s-%d-%s", clusterNamespacedName.Name, rackID, revision)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      stsName,
			Namespace: clusterNamespacedName.Namespace,
		},
	}

	return k8sClient.Delete(ctx, sts)
}

func changeRackRevision(k8sClient client.Client, ctx goctx.Context,
	clusterNamespacedName types.NamespacedName) *asdbv1.AerospikeCluster {
	// Start migration
	updatedCluster, err := getCluster(k8sClient, ctx, clusterNamespacedName)
	Expect(err).ToNot(HaveOccurred())

	updatedCluster.Spec.RackConfig.Racks[0].Revision = versionV2

	err = updateClusterWithNoWait(k8sClient, ctx, updatedCluster)
	Expect(err).ToNot(HaveOccurred())

	return updatedCluster
}
