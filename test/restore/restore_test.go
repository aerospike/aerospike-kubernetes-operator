package restore

import (
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	asdbv1beta1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1beta1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/backup"
	backupservice "github.com/aerospike/aerospike-kubernetes-operator/v4/test/backup_service"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
)

var _ = Describe(
	"Restore Test", Ordered, ContinueOnFailure, func() {
		var (
			restore     *asdbv1beta1.AerospikeRestore
			err         error
			restoreNsNm = types.NamespacedName{
				Namespace: namespace,
				Name:      "sample-restore",
			}
		)

		BeforeAll(func() {
			DeferCleanup(deleteScanModeRestorePrereqs)
			deployScanModeRestorePrereqs()
		})

		AfterEach(func() {
			Expect(deleteRestore(k8sClient, restore)).ToNot(HaveOccurred())
		})

		Context(
			"When doing Invalid operations", func() {
				It("Should fail when wrong format restore config is given", func() {
					config := getRestoreConfigInMap(backupDataPath)

					// change the format from a single element to slice
					config["destination"] = []interface{}{config["destination"]}

					configBytes, mErr := json.Marshal(config)
					Expect(mErr).ToNot(HaveOccurred())

					restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Full, configBytes)
					err = createRestore(k8sClient, restore)
					Expect(err).To(HaveOccurred())
				})

				It("Should fail when un-supported field is given in restore config", func() {
					config := getRestoreConfigInMap(backupDataPath)
					config["unknown"] = "unknown"

					configBytes, mErr := json.Marshal(config)
					Expect(mErr).ToNot(HaveOccurred())

					restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Full, configBytes)
					err = createRestore(k8sClient, restore)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("unknown field"))
				})

				It("Should fail when spec is updated", func() {
					restore, err = newRestore(restoreNsNm, asdbv1beta1.Full)
					Expect(err).ToNot(HaveOccurred())

					err = createRestore(k8sClient, restore)
					Expect(err).ToNot(HaveOccurred())

					restore, err = getRestoreObj(k8sClient, restoreNsNm)
					Expect(err).ToNot(HaveOccurred())

					restore.Spec.Type = asdbv1beta1.Incremental

					err = k8sClient.Update(testCtx, restore)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("aerospikeRestore Spec is immutable"))
				})

				It("Should fail restore when wrong backup path is given", func() {
					config := getRestoreConfigInMap("wrong-backup-path")

					configBytes, mErr := json.Marshal(config)
					Expect(mErr).ToNot(HaveOccurred())

					restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Full, configBytes)

					err = createRestoreWithTO(k8sClient, restore, 30*time.Second)
					Expect(err).To(HaveOccurred())
				})

				It("Should fail when routine/time is not given for Timestamp restore type", func() {
					// getRestoreConfigInMap returns restore config without a routine, time and with source type
					restoreConfig := getRestoreConfigInMap(backupDataPath)
					delete(restoreConfig, asdbv1beta1.SourceKey)
					delete(restoreConfig, asdbv1beta1.BackupDataPathKey)

					configBytes, mErr := json.Marshal(restoreConfig)
					Expect(mErr).ToNot(HaveOccurred())

					restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Timestamp, configBytes)

					err = createRestore(k8sClient, restore)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("empty field validation error: \"time\" required"))
				})

				It("Should fail when routine field is given for Full/Incremental restore type", func() {
					restoreConfig := getRestoreConfigInMap(backupDataPath)
					restoreConfig[asdbv1beta1.RoutineKey] = "test-routine"

					configBytes, mErr := json.Marshal(restoreConfig)
					Expect(mErr).ToNot(HaveOccurred())

					restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Full, configBytes)

					err = createRestore(k8sClient, restore)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("routine field is not allowed in restore config"))
				})

				It("Should fail when time field is given for Full/Incremental restore type", func() {
					restoreConfig := getRestoreConfigInMap(backupDataPath)
					restoreConfig[asdbv1beta1.TimeKey] = 1722408895094

					configBytes, mErr := json.Marshal(restoreConfig)
					Expect(mErr).ToNot(HaveOccurred())

					restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Full, configBytes)

					err = createRestore(k8sClient, restore)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("time field is not allowed in restore config"))
				})
			})

		Context(
			"When doing valid operations", func() {
				It(
					"Should complete restore for Full restore type", func() {
						restore, err = newRestore(restoreNsNm, asdbv1beta1.Full)
						Expect(err).ToNot(HaveOccurred())

						err = createRestore(k8sClient, restore)
						Expect(err).ToNot(HaveOccurred())

						err = validateRestoredData(k8sClient)
						Expect(err).ToNot(HaveOccurred())
					},
				)

				It(
					"Should complete restore for Full restore type and with TLS configured", func() {
						restore, err = newRestoreWithTLS(restoreNsNm, asdbv1beta1.Full)
						Expect(err).ToNot(HaveOccurred())

						err = createRestore(k8sClient, restore)
						Expect(err).ToNot(HaveOccurred())

						err = validateRestoredData(k8sClient)
						Expect(err).ToNot(HaveOccurred())
					},
				)

				It(
					"Should complete restore for Incremental restore type", func() {
						restore, err = newRestore(restoreNsNm, asdbv1beta1.Incremental)
						Expect(err).ToNot(HaveOccurred())

						err = createRestore(k8sClient, restore)
						Expect(err).ToNot(HaveOccurred())

						err = validateRestoredData(k8sClient)
						Expect(err).ToNot(HaveOccurred())
					},
				)

				It(
					"Should complete restore for Timestamp restore type", func() {
						var configBytes []byte

						configBytes, err = getTimeStampRestoreConfigBytes(
							getRestoreConfigInMap(backupDataPath), backupDataPath)
						Expect(err).ToNot(HaveOccurred())

						restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Timestamp, configBytes)

						err = createRestore(k8sClient, restore)
						Expect(err).ToNot(HaveOccurred())

						err = validateRestoredData(k8sClient)
						Expect(err).ToNot(HaveOccurred())
					},
				)

				It(
					"Should complete restore for Timestamp restore type and with TLS configured", func() {
						var configBytes []byte

						configBytes, err = getTimeStampRestoreConfigBytes(
							getRestoreConfigWithTLSInMap(backupDataPath), backupDataPath)
						Expect(err).ToNot(HaveOccurred())

						restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Timestamp, configBytes)

						err = createRestore(k8sClient, restore)
						Expect(err).ToNot(HaveOccurred())

						err = validateRestoredData(k8sClient)
						Expect(err).ToNot(HaveOccurred())
					},
				)

				It(
					"Should accept source override for Timestamp restore type", func() {
						restoreConfig, mErr := getTimeStampRestoreConfig(getRestoreConfigInMap(backupDataPath), backupDataPath)
						Expect(mErr).ToNot(HaveOccurred())

						restoreConfig[asdbv1beta1.SourceNameKey] = "local"

						configBytes, mErr := getRestoreConfBytes(restoreConfig)
						Expect(mErr).ToNot(HaveOccurred())

						restore = newRestoreWithConfig(restoreNsNm, asdbv1beta1.Timestamp, configBytes)

						err = createRestore(k8sClient, restore)
						Expect(err).ToNot(HaveOccurred())

						err = validateRestoredData(k8sClient)
						Expect(err).ToNot(HaveOccurred())
					},
				)
			})
	})

// deployScanModeRestorePrereqs deploys the backup service, the source cluster with data and its backup, and the
// destination cluster that the scan-mode restore specs use.
func deployScanModeRestorePrereqs() {
	By("Deploy Backup Service")

	backupService, err := backupservice.NewBackupServiceWithTLSSecretMounts(
		test.GetNamespacedName("backup-service", namespace))
	Expect(err).ToNot(HaveOccurred())

	backupService.Spec.Service = &asdbv1beta1.Service{
		Type: corev1.ServiceTypeLoadBalancer,
	}

	backupServiceName = backupService.Name
	backupServiceNamespace = backupService.Namespace

	err = backupservice.DeployBackupService(k8sClient, backupService)
	Expect(err).ToNot(HaveOccurred())

	cascadeDeleteTrue := true

	By(fmt.Sprintf("Deploy source Aerospike Cluster: %s", sourceAerospikeClusterNsNm.String()))
	aeroCluster := cluster.CreateBasicTLSCluster(sourceAerospikeClusterNsNm, 2)
	aeroCluster.Spec.Storage.BlockVolumePolicy.InputCascadeDelete = &cascadeDeleteTrue
	aeroCluster.Spec.Storage.FileSystemVolumePolicy.InputCascadeDelete = &cascadeDeleteTrue

	err = cluster.DeployCluster(k8sClient, testCtx, aeroCluster)
	Expect(err).ToNot(HaveOccurred())

	aeroCluster, err = cluster.GetCluster(k8sClient, testCtx, sourceAerospikeClusterNsNm)
	Expect(err).ToNot(HaveOccurred())

	err = cluster.WriteDataToCluster(
		aeroCluster, k8sClient, []string{"test"},
	)
	Expect(err).NotTo(HaveOccurred())

	backupObj, err := backup.NewBackupWithTLS(backupNsNm)
	Expect(err).ToNot(HaveOccurred())

	// Point to current suite's backup service
	backupObj.Spec.BackupService.Name = backupServiceName
	backupObj.Spec.BackupService.Namespace = backupServiceNamespace

	err = backup.CreateBackup(k8sClient, backupObj)
	Expect(err).ToNot(HaveOccurred())

	backupDataPaths, err := backup.GetBackupDataPaths(k8sClient, backupObj)
	Expect(err).ToNot(HaveOccurred())

	pkgLog.Info(fmt.Sprintf("BackupDataPaths: %v", backupDataPaths))
	Expect(backupDataPaths).ToNot(BeEmpty())

	// Example backupDataPath = "test-sample-backup-test-routine/backup/1722353745635/data/test"
	backupDataPath = backupDataPaths[0]

	By(fmt.Sprintf("Deploy destination Aerospike Cluster: %s", destinationAerospikeClusterNsNm.String()))
	aeroCluster = cluster.CreateBasicTLSCluster(destinationAerospikeClusterNsNm, 2)
	aeroCluster.Spec.Storage.BlockVolumePolicy.InputCascadeDelete = &cascadeDeleteTrue
	aeroCluster.Spec.Storage.FileSystemVolumePolicy.InputCascadeDelete = &cascadeDeleteTrue

	err = cluster.DeployCluster(k8sClient, testCtx, aeroCluster)
	Expect(err).ToNot(HaveOccurred())
}

// deleteScanModeRestorePrereqs deletes what deployScanModeRestorePrereqs deployed.
func deleteScanModeRestorePrereqs() {
	By("Delete Aerospike Cluster")

	aeroClusters := []asdbv1.AerospikeCluster{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      sourceAerospikeClusterNsNm.Name,
				Namespace: sourceAerospikeClusterNsNm.Namespace,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      destinationAerospikeClusterNsNm.Name,
				Namespace: destinationAerospikeClusterNsNm.Namespace,
			},
		},
	}

	for idx := range aeroClusters {
		aeroCluster := aeroClusters[idx]
		Expect(cluster.DeleteCluster(k8sClient, testCtx, &aeroCluster)).ToNot(HaveOccurred())
		Expect(cluster.CleanupPVC(k8sClient, aeroCluster.Namespace, aeroCluster.Name)).ToNot(HaveOccurred())
	}

	By("Delete Backup")

	backupObj := asdbv1beta1.AerospikeBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backupNsNm.Name,
			Namespace: backupNsNm.Namespace,
		},
	}

	err := backup.DeleteBackup(k8sClient, &backupObj)
	Expect(err).ToNot(HaveOccurred())

	By("Delete Backup Service")

	backupService := asdbv1beta1.AerospikeBackupService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      backupServiceName,
			Namespace: backupServiceNamespace,
		},
	}

	err = backupservice.DeleteBackupService(k8sClient, &backupService)
	Expect(err).ToNot(HaveOccurred())
}
