// Package testutil provides shared test helpers used across multiple test packages
// (e.g. envtests, cluster). Prefer this package for generic utilities; keep
// cluster-specific helpers in test/cluster.
package testutil

import (
	"fmt"
	"os/exec"
	"strings"
)

const (
	// BaseEnterpriseImage is the repo for Aerospike Enterprise server images.
	BaseEnterpriseImage = "aerospike/aerospike-server-enterprise"
	BaseFederalImage    = "aerospike/aerospike-server-federal"
	LatestServerVersion = "8.2.1.0"
	Pre810ServerVersion = "8.0.0.0"
	// LatestFederalServerVersion is the last federal server release. Federal images are no longer
	// published after it, so the federal tests stay on this version as LatestServerVersion moves on.
	LatestFederalServerVersion = "8.2.0.0"
	// BackupRestoreServerVersion is the first Aerospike server version with the backup-restore preview feature.
	BackupRestoreServerVersion = "8.2.1.0"
	// CgroupMemTrackingServerVersion is the minimum Aerospike server version that requires
	// aerospikeConfig.service.cgroup-mem-tracking to be set to true.
	CgroupMemTrackingServerVersion = "8.1.2.0"
	// IndexCheckpointPreviewServerVersion is the minimum Aerospike server version that supports the checkpointing feature
	// configuration keys.
	IndexCheckpointPreviewServerVersion = "8.2.0.0"
	// IndexCheckpointGAServerVersion is the first Aerospike server version where index-checkpoint is GA:
	// its config keys need no opt-in, and "index-checkpoint" is no longer a valid preview feature name.
	IndexCheckpointGAServerVersion    = "8.2.1.0"
	InvalidImageVersion               = "3.0.0.4"
	StorageClass                      = "ssd"
	ClusterNameConfig                 = "cluster-name"
	DefaultNamespace                  = "default"
	DefaultDevicePath                 = "/test/dev/xvdf"
	WebhookErrorPrefix                = "vaerospikecluster.kb.io"
	MutatingClusterWebhookErrorPrefix = "maerospikecluster.kb.io"
	CRDSchemaErrorPrefix              = "AerospikeCluster.asdb.aerospike.com"
	BackupWebhookErrorPrefix          = "vaerospikebackup.kb.io"
	BackupCRDSchemaErrorPrefix        = "AerospikeBackup.asdb.aerospike.com"
	BackupServiceCRDSchemaErrorPrefix = "AerospikeBackupService.asdb.aerospike.com"
	BackupServiceWebhookErrorPrefix   = "vaerospikebackupservice.kb.io"
	RestoreCRDSchemaErrorPrefix       = "AerospikeRestore.asdb.aerospike.com"
	RestoreWebhookErrorPrefix         = "vaerospikerestore.kb.io"
)

var (
	LatestEnterpriseImage = fmt.Sprintf("%s:%s", BaseEnterpriseImage, LatestServerVersion)
	Pre810EnterpriseImage = fmt.Sprintf("%s:%s", BaseEnterpriseImage, Pre810ServerVersion)
	Pre810FederalImage    = fmt.Sprintf("%s:%s", BaseFederalImage, Pre810ServerVersion)
	LatestFederalImage    = fmt.Sprintf("%s:%s", BaseFederalImage, LatestFederalServerVersion)
	InvalidImage          = fmt.Sprintf("%s:%s", BaseEnterpriseImage, InvalidImageVersion)
)

// GetEnterpriseImage returns the full image string for the default (or given)
// Aerospike Enterprise server version. Use this from envtests or any other packages
// when you need a valid image.
func GetEnterpriseImage(version string) string {
	if version == "" {
		version = LatestServerVersion
	}

	return BaseEnterpriseImage + ":" + version
}

func GetGitRepoRootPath() (string, error) {
	path, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(path)), nil
}
