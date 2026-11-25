package v1beta1

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	lib "github.com/aerospike/aerospike-management-lib"
)

const BackupSvcMinSupportedVersion = "3.0.0"

// BackupSvcNewOnDemandAPIVersion is the minimum ABS version that supports the new on-demand backup
// endpoints POST /v1/backups/full/{name} and POST /v1/backups/incremental/{name}.
// Versions below this fall back to the deprecated POST /v1/backups/schedule/{name}.
const BackupSvcNewOnDemandAPIVersion = "3.5.0"

// BackupSvcHTTPSMinVersion is the minimum ABS version with the service.https listener. An older backup service does
// not start with a config that has it.
const BackupSvcHTTPSMinVersion = "3.7.0"

// BackupSvcServerModeMinVersion is the minimum ABS version with service.backup.backup-mode. An older backup service
// does not know the field.
const BackupSvcServerModeMinVersion = "3.8.0"

func ValidateBackupSvcVersion(image string) (string, error) {
	version, err := asdbv1.GetImageVersion(image)
	if err != nil {
		return version, err
	}

	val, err := lib.CompareVersions(version, BackupSvcMinSupportedVersion)
	if err != nil {
		return version, fmt.Errorf("failed to check backup service image version: %v", err)
	}

	if val < 0 {
		return version, fmt.Errorf("backup service version %s is not supported. Minimum supported version is %s",
			version, BackupSvcMinSupportedVersion)
	}

	return version, nil
}

// ValidateBackupSvcSupportedVersion validates the supported backup service version.
// It returns an error if the backup service version is less than 3.0.0.
func ValidateBackupSvcSupportedVersion(k8sClient client.Client, name, namespace string) (string, error) {
	return ValidateBackupSvcSupportedVersionWithReader(k8sClient, name, namespace)
}

// ValidateBackupSvcSupportedVersionWithReader is ValidateBackupSvcSupportedVersion for callers that have only a
// client.Reader, such as the manager's API reader.
func ValidateBackupSvcSupportedVersionWithReader(reader client.Reader, name, namespace string) (string, error) {
	var backupSvc AerospikeBackupService

	if err := reader.Get(context.TODO(),
		types.NamespacedName{Name: name, Namespace: namespace},
		&backupSvc,
	); err != nil {
		return "", err
	}

	return ValidateBackupSvcVersion(backupSvc.Spec.Image)
}

func NamePrefix(nsNm types.NamespacedName) string {
	return nsNm.Namespace + "-" + nsNm.Name
}
