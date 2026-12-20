package v1

import v1 "k8s.io/api/core/v1"

const (
	baseVersion                            = "6.0.0.0"
	baseInitVersion                        = "1.0.0"
	minInitVersionForDynamicConf           = "2.2.0"
	minInitVersionForIPv6                  = "2.6.0"
	minInitVersionForNLB                   = "2.6.0"
	minVersionForEnterprisePKIOnlyAuthMode = "8.1.0.0"
	minVersionForCgroupMemTracking         = "8.1.2.0"
	// minVersionForTLS13 is the first server version that accepts TLSv1.3 in protocols.
	minVersionForTLS13 = "8.2.1.0"
)

func getContainerNames(containers []v1.Container) []string {
	containerNames := make([]string, 0, len(containers))

	for idx := range containers {
		containerNames = append(containerNames, containers[idx].Name)
	}

	return containerNames
}
