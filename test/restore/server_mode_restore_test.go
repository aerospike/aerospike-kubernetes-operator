package restore

import (
	"fmt"
	"time"

	as "github.com/aerospike/aerospike-client-go/v8"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	asdbv1beta1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1beta1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/backup"
	backupservice "github.com/aerospike/aerospike-kubernetes-operator/v4/test/backup_service"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/fixtures/backupconfig"
)

const (
	serverModeS3Bucket       = "aerospike-kubernetes-operator-test"
	serverModeNamespace      = "test"
	serverModeSet            = "server-mode"
	serverModeRestoreTimeout = 5 * time.Minute
)

var _ = Describe("Server mode backup and restore", Ordered, func() {
	var (
		clusterNsNm = types.NamespacedName{Name: "server-mode-aerocluster", Namespace: namespace}
		absNsNm     = types.NamespacedName{Name: "server-mode-backup-service", Namespace: namespace}
		backupNsNm  = types.NamespacedName{Name: "server-mode-backup", Namespace: namespace}
		restoreNsNm = types.NamespacedName{Name: "server-mode-restore", Namespace: namespace}
		// A path per run keeps the backups of earlier runs out of the backup list.
		s3Path = fmt.Sprintf("server-mode-e2e/%d", time.Now().UnixNano())

		// inBackup is in the backup; afterBackup is written after it.
		inBackup    = mustKey("in-backup")
		afterBackup = mustKey("after-backup")

		aeroCluster    *asdbv1.AerospikeCluster
		backupDataPath string
	)

	BeforeAll(func() {
		By("Deploy a cluster with the backup-restore preview")

		Expect(cluster.DeployCluster(k8sClient, testCtx, serverModeCluster(clusterNsNm))).To(Succeed())
		DeferCleanup(func() {
			Expect(cluster.DeleteCluster(k8sClient, testCtx, serverModeCluster(clusterNsNm))).To(Succeed())
			Expect(cluster.CleanupPVC(k8sClient, clusterNsNm.Namespace, clusterNsNm.Name)).To(Succeed())
		})

		var err error

		aeroCluster, err = cluster.GetCluster(k8sClient, testCtx, clusterNsNm)
		Expect(err).ToNot(HaveOccurred())
		Expect(putRecord(aeroCluster, inBackup)).To(Succeed())

		By("Deploy a backup service in server mode")

		backupService, err := backupservice.NewBackupService(absNsNm)
		Expect(err).ToNot(HaveOccurred())

		backupService.Spec.Image = backupconfig.BackupServiceServerModeDevImage
		backupService.Spec.Config.Raw = backupconfig.MustMarshalConfig(serverModeBackupServiceConfig(s3Path))
		backupService.Spec.Service = &asdbv1beta1.Service{Type: corev1.ServiceTypeLoadBalancer}

		Expect(backupservice.DeployBackupService(k8sClient, backupService)).To(Succeed())
		DeferCleanup(backupservice.DeleteBackupService, k8sClient, backupService)

		By("Take a server backup")

		backupObj := serverModeBackup(backupNsNm, absNsNm, clusterNsNm)
		Expect(backup.CreateBackup(k8sClient, backupObj)).To(Succeed())
		DeferCleanup(backup.DeleteBackup, k8sClient, backupObj)

		backupDataPaths, err := backup.GetBackupDataPaths(k8sClient, backupObj)
		Expect(err).ToNot(HaveOccurred())
		Expect(backupDataPaths).ToNot(BeEmpty())

		backupDataPath = backupDataPaths[0]

		// Stop the routine, so that no server backup starts while a restore runs.
		Expect(backup.DeleteBackup(k8sClient, backupObj)).To(Succeed())
	})

	BeforeEach(func() {
		Expect(deleteRecord(aeroCluster, inBackup)).To(Succeed())
		Expect(putRecord(aeroCluster, afterBackup)).To(Succeed())
	})

	DescribeTable("restores the backup by policy.mode",
		func(mode string, afterBackupStays bool) {
			restore := serverModeRestore(restoreNsNm, absNsNm, clusterNsNm, s3Path, backupDataPath, mode)
			DeferCleanup(deleteRestore, k8sClient, restore)

			Expect(createRestoreWithTO(k8sClient, restore, serverModeRestoreTimeout)).To(Succeed())

			Expect(recordExists(aeroCluster, inBackup)).To(BeTrue())
			Expect(recordExists(aeroCluster, afterBackup)).To(Equal(afterBackupStays))
		},
		// strict clears the namespace before it loads the backup.
		Entry("strict", "strict", false),
		// fuzzy writes the backup into the live namespace.
		Entry("fuzzy", "fuzzy", true),
	)
})

// serverModeCluster returns an AP cluster whose admin user can run server backups and restores, and whose pods
// read the S3 credentials from the aws-secret.
func serverModeCluster(nsNm types.NamespacedName) *asdbv1.AerospikeCluster {
	aeroCluster := cluster.CreateDummyAerospikeClusterWithRF(nsNm, 2, 2)
	aeroCluster.Spec.PreviewFeatures = []string{asdbv1.PreviewFeatureBackupRestore}

	admin := &aeroCluster.Spec.AerospikeAccessControl.Users[0]
	admin.Roles = append(admin.Roles, "backup-admin", "restore-admin", "truncate")

	aeroCluster.Spec.Storage.BlockVolumePolicy.InputCascadeDelete = ptr.To(true)
	aeroCluster.Spec.Storage.FileSystemVolumePolicy.InputCascadeDelete = ptr.To(true)
	aeroCluster.Spec.Storage.Volumes = append(aeroCluster.Spec.Storage.Volumes, asdbv1.VolumeSpec{
		Name: test.AWSSecretName,
		Source: asdbv1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: test.AWSSecretName},
		},
		// HOME of the asd process.
		Aerospike: &asdbv1.AerospikeServerVolumeAttachment{Path: "/root/.aws"},
	})

	return aeroCluster
}

func serverModeS3Storage(path string) map[string]interface{} {
	return map[string]interface{}{
		"bucket":     serverModeS3Bucket,
		"path":       path,
		"s3-region":  "us-east-1",
		"s3-profile": "default",
	}
}

func serverModeBackupServiceConfig(s3Path string) map[string]interface{} {
	config := backupconfig.BackupServiceServerModeConfig()
	storage := config[asdbv1beta1.StorageKey].(map[string]interface{})
	storage[backupconfig.ServerModeStorage] = map[string]interface{}{"s3-storage": serverModeS3Storage(s3Path)}

	return config
}

func serverModeBackup(backupNsNm, absNsNm, clusterNsNm types.NamespacedName) *asdbv1beta1.AerospikeBackup {
	config := backupconfig.BackupCRConfig(asdbv1beta1.NamePrefix(backupNsNm), clusterHost(clusterNsNm),
		backupconfig.IntegrationRoutineCrons)

	routines := config[asdbv1beta1.BackupRoutinesKey].(map[string]interface{})
	routine := routines[backupconfig.BuildRoutineNameForBackup(backupNsNm)].(map[string]interface{})
	routine["storage"] = backupconfig.ServerModeStorage

	return &asdbv1beta1.AerospikeBackup{
		ObjectMeta: metav1.ObjectMeta{Name: backupNsNm.Name, Namespace: backupNsNm.Namespace},
		Spec: asdbv1beta1.AerospikeBackupSpec{
			BackupService: asdbv1beta1.BackupService{Name: absNsNm.Name, Namespace: absNsNm.Namespace},
			Config:        runtime.RawExtension{Raw: backupconfig.MustMarshalConfig(config)},
		},
	}
}

func serverModeRestore(
	restoreNsNm, absNsNm, clusterNsNm types.NamespacedName, s3Path, backupDataPath, mode string,
) *asdbv1beta1.AerospikeRestore {
	config := map[string]interface{}{
		"destination": map[string]interface{}{
			"label": "destinationCluster",
			"credentials": map[string]interface{}{
				"password": "admin123",
				"user":     "admin",
			},
			"seed-nodes": []map[string]interface{}{
				{"host-name": clusterHost(clusterNsNm), "port": 3000},
			},
		},
		"policy":                      map[string]interface{}{"mode": mode, "parallel": 3},
		asdbv1beta1.SourceKey:         map[string]interface{}{"s3-storage": serverModeS3Storage(s3Path)},
		asdbv1beta1.BackupDataPathKey: backupDataPath,
	}

	restore := newRestoreWithConfig(restoreNsNm, asdbv1beta1.Full, backupconfig.MustMarshalConfig(config))
	restore.Spec.BackupService = asdbv1beta1.BackupService{Name: absNsNm.Name, Namespace: absNsNm.Namespace}
	// A Go-built spec sends 0s, which skips the CRD default and stops the status polling.
	restore.Spec.PollingPeriod = metav1.Duration{Duration: 10 * time.Second}

	return restore
}

func clusterHost(clusterNsNm types.NamespacedName) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", clusterNsNm.Name, clusterNsNm.Namespace)
}

func mustKey(userKey string) *as.Key {
	key, err := as.NewKey(serverModeNamespace, serverModeSet, userKey)
	if err != nil {
		panic(err)
	}

	return key
}

func putRecord(aeroCluster *asdbv1.AerospikeCluster, key *as.Key) error {
	asClient, err := cluster.GetAerospikeClient(aeroCluster, k8sClient)
	if err != nil {
		return err
	}

	defer asClient.Close()

	return asClient.Put(nil, key, as.BinMap{"bin": key.Value().String()})
}

func deleteRecord(aeroCluster *asdbv1.AerospikeCluster, key *as.Key) error {
	asClient, err := cluster.GetAerospikeClient(aeroCluster, k8sClient)
	if err != nil {
		return err
	}

	defer asClient.Close()

	_, err = asClient.Delete(nil, key)

	return err
}

func recordExists(aeroCluster *asdbv1.AerospikeCluster, key *as.Key) (bool, error) {
	asClient, err := cluster.GetAerospikeClient(aeroCluster, k8sClient)
	if err != nil {
		return false, err
	}

	defer asClient.Close()

	return asClient.Exists(nil, key)
}
