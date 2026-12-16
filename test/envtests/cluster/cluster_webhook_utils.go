package cluster

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test"
	testCluster "github.com/aerospike/aerospike-kubernetes-operator/v4/test/cluster"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/envtests"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/test/testutil"
)

const (
	aerospikeConfigVolName = "aerospike-config-secret"
	workDir                = "/opt/aerospike"
	otherStorageClass      = "other-storage-class"
)

func uniqueNamespacedName(suffix string) types.NamespacedName {
	name := fmt.Sprintf("envtests-%s", suffix)

	return test.GetNamespacedName(name, testutil.DefaultNamespace)
}

// setNamespaceReplicationFactor sets replication-factor on the cluster-level config. The
// mutating webhook copies that into every rack, so racks need no separate handling — and
// writing their computed AerospikeConfig directly would be discarded anyway, since
// updateRacksAerospikeConfigFromGlobal rebuilds it from the global config and the rack's
// InputAerospikeConfig.
func setNamespaceReplicationFactor(cluster *asdbv1.AerospikeCluster, rf int) {
	if cluster.Spec.AerospikeConfig == nil {
		return
	}

	nsList, ok := cluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
	if !ok {
		return
	}

	for idx := range nsList {
		ns, ok := nsList[idx].(map[string]interface{})
		if !ok {
			continue
		}

		ns[asdbv1.ConfKeyReplicationFactor] = rf
	}
}

// apNamespaceMemoryDataSizeOnly returns an AP namespace with pure in-memory storage (no devices/files).
func apNamespaceMemoryDataSizeOnly(name string, rf int) map[string]interface{} {
	return map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: rf,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			"type":      "memory",
			"data-size": 1073741824,
		},
	}
}

// apNamespaceDeviceWithIndexMounts returns an AP namespace with data on the device storage-engine and
// its indexKey (index-type or sindex-type) on flash with the given mounts.
func apNamespaceDeviceWithIndexMounts(
	name string, rf int, indexKey string, mounts []interface{},
) map[string]interface{} {
	ns := apNamespaceDeviceWithPath(name, rf, testutil.DefaultDevicePath)
	ns[indexKey] = map[string]interface{}{
		"type":          "flash",
		"mounts":        mounts,
		"mounts-budget": 4294967296,
	}

	return ns
}

// apNamespaceMemoryWithDevices returns an AP in-memory namespace listing persistence device paths.
func apNamespaceMemoryWithDevices(name string, rf int, devices []interface{}) map[string]interface{} {
	return map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: rf,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			"type":    "memory",
			"devices": devices,
		},
	}
}

// apNamespaceDeviceWithPath returns an AP namespace with device storage-engine (non-SC).
func apNamespaceDeviceWithPath(name string, rf int, devicePath string) map[string]interface{} {
	return map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: rf,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			"type":    "device",
			"devices": []interface{}{devicePath},
		},
	}
}

// apNamespaceMemoryBadFileTypes returns an AP in-memory namespace with a non-string entry in storage-engine.files.
func apNamespaceMemoryBadFileTypes(name string, rf int) map[string]interface{} {
	return map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: rf,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			"type":  "memory",
			"files": []interface{}{1},
		},
	}
}

// apNamespaceMemoryInvalidDevicesType returns an AP in-memory namespace
// with storage-engine.devices set to a string (invalid type).
func apNamespaceMemoryInvalidDevicesType(name string, rf int) map[string]interface{} {
	return map[string]interface{}{
		asdbv1.ConfKeyName:              name,
		asdbv1.ConfKeyReplicationFactor: rf,
		asdbv1.ConfKeyStorageEngine: map[string]interface{}{
			"type":    "memory",
			"devices": "not-a-list",
		},
	}
}

func getStorageSpecForDevice(devicePath string) asdbv1.AerospikeStorageSpec {
	initM := asdbv1.AerospikeVolumeMethodDeleteFiles

	return asdbv1.AerospikeStorageSpec{
		BlockVolumePolicy: asdbv1.AerospikePersistentVolumePolicySpec{
			InputCascadeDelete: ptr.To(false),
		},
		FileSystemVolumePolicy: asdbv1.AerospikePersistentVolumePolicySpec{
			InputInitMethod:    &initM,
			InputCascadeDelete: ptr.To(false),
		},
		Volumes: []asdbv1.VolumeSpec{
			{
				Name: "ns",
				Source: asdbv1.VolumeSource{
					PersistentVolume: &asdbv1.PersistentVolumeSpec{
						Size:         resource.MustParse("1Gi"),
						StorageClass: testutil.StorageClass,
						VolumeMode:   corev1.PersistentVolumeBlock,
					},
				},
				Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
					Path: devicePath,
				},
			},
			{
				Name: "workdir",
				Source: asdbv1.VolumeSource{
					PersistentVolume: &asdbv1.PersistentVolumeSpec{
						Size:         resource.MustParse("1Gi"),
						StorageClass: testutil.StorageClass,
						VolumeMode:   corev1.PersistentVolumeFilesystem,
					},
				},
				Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
					Path: workDir,
				},
			},
			{
				Name: aerospikeConfigVolName,
				Source: asdbv1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: test.AerospikeSecretName,
					},
				},
				Aerospike: &asdbv1.AerospikeServerVolumeAttachment{
					Path: "/etc/aerospike/secret",
				},
			},
		},
	}
}

func rackNSOverride(devicePath string) *asdbv1.AerospikeConfigSpec {
	return &asdbv1.AerospikeConfigSpec{
		Value: map[string]interface{}{
			asdbv1.ConfKeyNamespace: []interface{}{
				map[string]interface{}{
					"name":               "test",
					"replication-factor": 2,
					"strong-consistency": true,
					asdbv1.ConfKeyStorageEngine: map[string]interface{}{
						"type":    "device",
						"devices": []interface{}{devicePath},
					},
				},
			},
		},
	}
}

// xdrDC returns an otherwise-valid xdr.dcs[] entry named dc1, merged with the given
// fields under test (auth-mode, auth-user, auth-password-file, connector, tls-name, ...).
func xdrDC(extra map[string]interface{}) map[string]interface{} {
	dc := map[string]interface{}{
		"name":               "dc1",
		"node-address-ports": []interface{}{"aeroclusterdst-0-0 3000"},
		"namespaces":         []interface{}{map[string]interface{}{"name": "test"}},
	}

	for k, v := range extra {
		dc[k] = v
	}

	return dc
}

func deleteCluster(ctx context.Context, nsName types.NamespacedName) {
	aeroCluster := &asdbv1.AerospikeCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nsName.Name,
			Namespace: nsName.Namespace,
		},
	}
	// Delete the cluster after each test
	Expect(testCluster.DeleteCluster(envtests.K8sClient, ctx, aeroCluster)).ToNot(HaveOccurred())
}

// removeHoldFinalizer clears the finalizers of a cluster that is being deleted and waits for it to go.
// It is a no-op when the cluster is already gone.
func removeHoldFinalizer(ctx context.Context, nsName types.NamespacedName) {
	current, err := testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
	if apierrors.IsNotFound(err) {
		return
	}

	Expect(err).ToNot(HaveOccurred())

	current.Finalizers = nil
	Expect(envtests.K8sClient.Update(ctx, current)).To(Succeed())

	Eventually(func() bool {
		_, err := testCluster.GetCluster(envtests.K8sClient, ctx, nsName)
		return apierrors.IsNotFound(err)
	}).Should(BeTrue())
}

func patchFirstPVStorageClassSpec(storage *asdbv1.AerospikeStorageSpec) {
	for i := range storage.Volumes {
		if storage.Volumes[i].Source.PersistentVolume != nil {
			storage.Volumes[i].Source.PersistentVolume.StorageClass = otherStorageClass

			return
		}
	}

	Fail("no PersistentVolume volume found in storage spec")
}

// podResourcesWithLimitsLessThanRequests returns resource requirements where limits are below requests
// (invalid per validateResourceAndLimits in the validating webhook).
func podResourcesWithLimitsLessThanRequests() *corev1.ResourceRequirements {
	return &corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("3Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("200m"),
			corev1.ResourceMemory: resource.MustParse("2Gi"),
		},
	}
}
