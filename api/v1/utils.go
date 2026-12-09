package v1

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	as "github.com/aerospike/aerospike-client-go/v8"
	internalerrors "github.com/aerospike/aerospike-kubernetes-operator/v4/errors"
)

var versionRegex = regexp.MustCompile(`(\d+(\.\d+)+)`)

const (
	// DefaultRackID is the ID for the default rack created when no racks are specified.
	DefaultRackID = 0
	MaxRackID     = 1000000
	MinRackID     = 1

	ServiceTLSPortName = "tls-service"
	ServicePortName    = "service"

	HeartbeatTLSPortName = "tls-heartbeat"
	HeartbeatPortName    = "heartbeat"

	FabricTLSPortName = "tls-fabric"
	FabricPortName    = "fabric"

	AdminTLSPortName = "tls-admin"
	AdminPortName    = "admin"

	InfoPortName = "info"

	DefaultFailedPodGracePeriodSeconds = 60
	RequeueIntervalSeconds10           = 10
	RequeueIntervalSeconds60           = 60

	WorkDirSubPathSmd = "smd"
	WorkDirSubPathUsr = "usr"
)

const (
	// Namespace keys.
	ConfKeyNamespace         = "namespaces"
	ConfKeyStorageEngine     = "storage-engine"
	ConfKeyReplicationFactor = "replication-factor"
	ConfKeyStrongConsistency = "strong-consistency"
	ConfKeyName              = "name"
	ConfKeyIndexType         = "index-type"
	ConfKeySindexType        = "sindex-type"
	ConfKeyMounts            = "mounts"
	ConfKeyType              = "type"
	ConfKeyDataSize          = "data-size"
	// ConfKeySkipCheckpoint is the only dynamic index-checkpoint key.
	ConfKeySkipCheckpoint             = "skip-checkpoint"
	ConfKeyIndexCheckpointThreads     = "index-checkpoint-threads"
	ConfKeyIndexCheckpointCompression = "index-checkpoint-compression"

	// Network section keys.
	ConfKeyNetwork          = "network"
	ConfKeyNetworkService   = "service"
	ConfKeyNetworkHeartbeat = "heartbeat"
	ConfKeyNetworkFabric    = "fabric"
	ConfKeyNetworkAdmin     = "admin"
	ConfKeyNetworkInfo      = "info"
	ConfKeyNetworkTLS       = "tls"

	// Ports and TLS keys.
	ConfKeyTLSName     = "tls-name"
	ConfKeyTLSPort     = "tls-port"
	ConfKeyPort        = "port"
	ConfKeyTLSCAPath   = "ca-path"
	ConfKeyTLSCAFile   = "ca-file"
	ConfKeyTLSCertFile = "cert-file"
	ConfKeyTLSKeyFile  = "key-file"

	// XDR keys.
	ConfKeyXdr                 = "xdr"
	ConfKeyXdrDCs              = "dcs"
	ConfKeyXdrConnector        = "connector"
	ConfKeyXdrAuthMode         = "auth-mode"
	ConfKeyXdrAuthUser         = "auth-user"
	ConfKeyXdrAuthPasswordFile = "auth-password-file"

	// XDR auth modes.
	XdrAuthModeNone             = "none"
	XdrAuthModeInternal         = "internal"
	XdrAuthModeExternal         = "external"
	XdrAuthModeExternalInsecure = "external-insecure"
	XdrAuthModePKI              = "pki"

	// Security keys.
	ConfKeySecurity                    = "security"
	confKeySecurityDefaultPasswordFile = "default-password-file"

	// mod-lua keys.
	ConfKeyModLua         = "mod-lua"
	ConfKeyAllowUnsafeLua = "allow-unsafe-lua"

	// Service section keys.
	ConfKeyService                    = "service"
	confKeyWorkDirectory              = "work-directory"
	ConfigKeyCgroupMemTracking        = "cgroup-mem-tracking"
	ConfKeyMigrateFillDelay           = "migrate-fill-delay"
	ConfKeyServiceIndexCheckpointPath = "index-checkpoint-path"
	ConfKeyEnforceFIPS                = "enforce-fips"

	// Defaults.
	DefaultWorkDirectory = "/opt/aerospike"

	// UBIRepoSuffix ends the repository name of UBI enterprise images, e.g. aerospike-server-enterprise-ubi.
	UBIRepoSuffix = "-ubi"
)

const (
	AerospikeServerContainerName                   = "aerospike-server"
	AerospikeInitContainerName                     = "aerospike-init"
	AerospikeInitContainerRegistryEnvVar           = "AEROSPIKE_KUBERNETES_INIT_REGISTRY"
	AerospikeInitContainerRegistryNamespaceEnvVar  = "AEROSPIKE_KUBERNETES_INIT_REGISTRY_NAMESPACE"
	AerospikeInitContainerNameTagEnvVar            = "AEROSPIKE_KUBERNETES_INIT_NAME_TAG"
	AerospikeInitContainerDefaultRegistry          = "docker.io"
	AerospikeInitContainerDefaultRegistryNamespace = "aerospike"
	AerospikeInitContainerDefaultNameAndTag        = "aerospike-kubernetes-init:2.6.0-dev1"
	AerospikeAppLabel                              = "app"
	AerospikeAppLabelValue                         = "aerospike-cluster"
	AerospikeCustomResourceLabel                   = "aerospike.com/cr"
	AerospikeRackIDLabel                           = "aerospike.com/rack-id"
	AerospikeRackRevisionLabel                     = "aerospike.com/rack-revision"
	AerospikeAPIVersionLabel                       = "aerospike.com/api-version"
	EvictionBlockedAnnotation                      = "aerospike.com/eviction-blocked"
	OverrideRackIDAnnotation                       = "aerospike.com/override-rack-id"
	// QuiesceAnnotation is set on a pod by the operator after the
	// cross-rack parallel quiesce pre-pass successfully quiesces it. It lets
	// subsequent reconcile cycles skip redundant Aerospike info calls when the
	// pod is already quiesced. The annotation is removed by reconcileQuiesceUndo
	// when the pod no longer needs to be quiesced.
	QuiesceAnnotation = "aerospike.com/quiesced"
	// QuiesceAnnotationValue is the value stored in QuiesceAnnotation
	// when the annotation is active.
	QuiesceAnnotationValue = "true"
	AerospikeAPIVersion    = "v1"
	// IndexCheckpointParkedAnnotation carries the aerospike-server container ID that was
	// parked for an index checkpoint.
	IndexCheckpointParkedAnnotation = "aerospike.com/index-checkpoint-parked"
	AerospikeConfAnnotation         = "aerospikeConf"
)

// Preview feature names recognized by the server's --preview flag.
const (
	PreviewFeatureIndexCheckpoint = "index-checkpoint"
)

// PreviewFeatureInfo describes the server version range for a preview feature.
type PreviewFeatureInfo struct {
	MinVersion string // first server version supporting this feature
	GAVersion  string // server version where the flag is no longer needed ("" = still preview)
}

// PreviewFeatureVersions maps known preview feature names to their version constraints.
//
// GAVersion currently only drives an admission warning. No preview feature has graduated yet,
// and the server has not decided whether a graduated name stays a tolerated --preview value or
// becomes an error, so setting GAVersion does not change which flags the operator passes.
var PreviewFeatureVersions = map[string]PreviewFeatureInfo{
	PreviewFeatureIndexCheckpoint: {MinVersion: "8.2.0.0", GAVersion: ""},
}

// GetConfiguredWorkDirectory returns the Aerospike work directory configured in aerospikeConfig.
func GetConfiguredWorkDirectory(aerospikeConfigSpec AerospikeConfigSpec) string {
	// Get namespace config.
	aerospikeConfig := aerospikeConfigSpec.Value

	serviceTmp := aerospikeConfig[ConfKeyService]
	if serviceTmp != nil {
		serviceConf := serviceTmp.(map[string]interface{})

		workDir, ok := serviceConf[confKeyWorkDirectory]
		if ok {
			return workDir.(string)
		}
	}

	return ""
}

// GetWorkDirectory returns the Aerospike work directory to be used for aerospikeConfig.
func GetWorkDirectory(aerospikeConfigSpec AerospikeConfigSpec) string {
	workDir := GetConfiguredWorkDirectory(aerospikeConfigSpec)
	if workDir != "" {
		return workDir
	}

	return DefaultWorkDirectory
}

func getInitContainerImage(registry, namespace, repoAndTag string) string {
	return fmt.Sprintf(
		"%s/%s/%s", strings.TrimSuffix(registry, "/"),
		strings.TrimSuffix(namespace, "/"),
		repoAndTag,
	)
}

func GetAerospikeInitContainerImage(aeroCluster *AerospikeCluster) string {
	registry := getInitContainerImageValue(
		aeroCluster, AerospikeInitContainerRegistryEnvVar,
		AerospikeInitContainerDefaultRegistry,
	)
	namespace := getInitContainerImageRegistryNamespace(aeroCluster)
	repoAndTag := getInitContainerImageValue(
		aeroCluster, AerospikeInitContainerNameTagEnvVar,
		AerospikeInitContainerDefaultNameAndTag,
	)

	return getInitContainerImage(registry, namespace, repoAndTag)
}

func getInitContainerImageRegistryNamespace(aeroCluster *AerospikeCluster) string {
	// Given in CR
	var namespace *string
	if aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec != nil {
		namespace = aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec.ImageRegistryNamespace
	}

	if namespace == nil {
		// Given in EnvVar
		envRegistryNamespace, found := os.LookupEnv(AerospikeInitContainerRegistryNamespaceEnvVar)
		if found {
			namespace = &envRegistryNamespace
		}
	}

	if namespace == nil {
		return AerospikeInitContainerDefaultRegistryNamespace
	}

	return *namespace
}

func getInitContainerImageValue(aeroCluster *AerospikeCluster, envVar, defaultValue string) string {
	var value string

	// Check in CR based on the valueType
	if aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec != nil {
		switch envVar {
		case AerospikeInitContainerRegistryEnvVar:
			value = aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec.ImageRegistry
		case AerospikeInitContainerNameTagEnvVar:
			value = aeroCluster.Spec.PodSpec.AerospikeInitContainerSpec.ImageNameAndTag
		}
	}

	// Check in EnvVar if not found in CR
	if value == "" {
		envVal, found := os.LookupEnv(envVar)
		if found {
			value = envVal
		}
	}

	// Return default values if still not found
	if value == "" {
		return defaultValue
	}

	return value
}

func ClusterNamespacedName(aeroCluster *AerospikeCluster) string {
	return NamespacedName(aeroCluster.Namespace, aeroCluster.Name)
}

// NamespacedName return namespaced name
func NamespacedName(namespace, name string) string {
	return fmt.Sprintf("%s/%s", namespace, name)
}

// ParseDockerImageTag parses input tag into registry, name and version.
func ParseDockerImageTag(tag string) (
	registry string, name string, version string,
) {
	if tag == "" {
		return "", "", ""
	}

	r := regexp.MustCompile(`(?P<registry>[^/]+/)?(?P<image>[^:]+)(?P<version>:.+)?`)
	matches := r.FindStringSubmatch(tag)

	if matches == nil {
		return "", "", ""
	}

	return matches[1], matches[2], strings.TrimPrefix(matches[3], ":")
}

// IsServiceTLSEnabled tells if service is tls enabled.
func IsServiceTLSEnabled(aerospikeConfigSpec *AerospikeConfigSpec) bool {
	aerospikeConfig := aerospikeConfigSpec.Value
	if networkConfInterface, ok := aerospikeConfig[ConfKeyNetwork]; ok {
		if networkConf, ok := networkConfInterface.(map[string]interface{}); ok {
			if serviceConfInterface, ok := networkConf[ConfKeyNetworkService]; ok {
				if serviceConf, ok := serviceConfInterface.(map[string]interface{}); ok {
					if _, ok := serviceConf[ConfKeyTLSName]; ok {
						return true
					}
				}
			}
		}
	}

	return false
}

// IsSecurityEnabled tells if security is enabled in cluster
// TODO: can an invalid map come here
func IsSecurityEnabled(aerospikeConfig map[string]interface{}) (bool, error) {
	if _, err := GetConfigContext(aerospikeConfig, "security"); err != nil {
		if errors.Is(err, internalerrors.ErrNotFound) {
			return false, nil
		}

		if errors.Is(err, internalerrors.ErrInvalidOrEmpty) {
			return true, nil
		}

		return false, err
	}

	return true, nil
}

func IsAttributeEnabled(
	aerospikeConfig map[string]interface{}, context, key string,
) (bool, error) {
	confMap, err := GetConfigContext(aerospikeConfig, context)
	if err != nil {
		return false, err
	}

	enabled, err := GetBoolConfig(confMap, key)
	if err != nil {
		return false, fmt.Errorf(
			"invalid aerospike.%s conf. %s", context, err.Error(),
		)
	}

	return enabled, nil
}

func GetConfigContext(
	aerospikeConfig map[string]interface{}, context string,
) (map[string]interface{}, error) {
	if aerospikeConfig == nil {
		return nil, fmt.Errorf("missing aerospike configuration")
	}

	if contextConfigMap, ok := aerospikeConfig[context]; ok {
		if validConfigMap, ok := contextConfigMap.(map[string]interface{}); ok {
			return validConfigMap, nil
		}

		return nil, fmt.Errorf(
			"invalid aerospike.%s conf. %w", context,
			internalerrors.ErrInvalidOrEmpty,
		)
	}

	return nil, fmt.Errorf(
		"context %s was %w", context, internalerrors.ErrNotFound,
	)
}

func GetBoolConfig(configMap map[string]interface{}, key string) (bool, error) {
	if enabled, ok := configMap[key]; ok {
		if value, ok := enabled.(bool); ok {
			return value, nil
		}

		return false, fmt.Errorf("%s: not valid", key)
	}

	return false, fmt.Errorf("%s: not present", key)
}

// IsAerospikeNamespacePresent indicates if the namespace is present in aerospikeConfig.
// Assumes the namespace section is validated.
func IsAerospikeNamespacePresent(
	aerospikeConfigSpec AerospikeConfigSpec, namespaceName string,
) bool {
	aerospikeConfig := aerospikeConfigSpec.Value

	// Get namespace config.
	if confs, ok := aerospikeConfig[ConfKeyNamespace].([]interface{}); ok {
		for _, nsConf := range confs {
			namespaceConf, ok := nsConf.(map[string]interface{})
			if !ok {
				// Should never happen
				return false
			}

			if namespaceConf[ConfKeyName] == namespaceName {
				return true
			}
		}
	}

	return false
}

// IsXdrEnabled indicates if XDR is enabled in aerospikeConfig.
func IsXdrEnabled(aerospikeConfigSpec AerospikeConfigSpec) bool {
	aerospikeConfig := aerospikeConfigSpec.Value
	xdrConf := aerospikeConfig[ConfKeyXdr]

	return xdrConf != nil
}

// GetXDRDCs returns the named entries of xdr.dcs from the aerospikeConfig. A dc with
// no name is skipped: aerospike-management-lib silently drops it when flattening the
// config, so it never reaches the deployed aerospike.conf.
func GetXDRDCs(aerospikeConfigSpec AerospikeConfigSpec) ([]map[string]interface{}, error) {
	config := aerospikeConfigSpec.Value

	xdrConfInterface, exists := config[ConfKeyXdr]
	if !exists || xdrConfInterface == nil {
		return nil, nil
	}

	xdrConf, ok := xdrConfInterface.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("aerospikeConfig.xdr not a valid map %v", xdrConfInterface)
	}

	dcListInterface, exists := xdrConf[ConfKeyXdrDCs]
	if !exists || dcListInterface == nil {
		return nil, nil
	}

	dcList, ok := dcListInterface.([]interface{})
	if !ok {
		return nil, fmt.Errorf("aerospikeConfig.xdr.dcs not a valid list %v", dcListInterface)
	}

	dcs := make([]map[string]interface{}, 0, len(dcList))

	for _, dcConfInterface := range dcList {
		dcConf, ok := dcConfInterface.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("aerospikeConfig.xdr.dcs entry not a valid map %v", dcConfInterface)
		}

		if name, _ := dcConf[ConfKeyName].(string); name != "" {
			dcs = append(dcs, dcConf)
		}
	}

	return dcs, nil
}

func ReadTLSAuthenticateClient(serviceConf map[string]interface{}) (
	[]string, error,
) {
	tlsAuthenticateClientConfig, ok := serviceConf["tls-authenticate-client"]
	if !ok {
		return nil, nil
	}

	switch value := tlsAuthenticateClientConfig.(type) {
	case string:
		return []string{value}, nil
	case []interface{}:
		tlsAuthenticateClientDomains := make([]string, len(value))

		for i := 0; i < len(value); i++ {
			item, ok := value[i].(string)
			if !ok {
				return nil, fmt.Errorf("invalid configuration element")
			}

			tlsAuthenticateClientDomains[i] = item
		}

		return tlsAuthenticateClientDomains, nil
	}

	return nil, fmt.Errorf("invalid configuration")
}

func GetServiceTLSNameAndPort(aeroConf *AerospikeConfigSpec) (tlsName string, port *int32) {
	return GetTLSNameAndPort(aeroConf, ConfKeyNetworkService)
}

func GetHeartbeatTLSNameAndPort(aeroConf *AerospikeConfigSpec) (tlsName string, port *int32) {
	return GetTLSNameAndPort(aeroConf, ConfKeyNetworkHeartbeat)
}

func GetFabricTLSNameAndPort(aeroConf *AerospikeConfigSpec) (tlsName string, port *int32) {
	return GetTLSNameAndPort(aeroConf, ConfKeyNetworkFabric)
}

func GetAdminTLSNameAndPort(aeroConf *AerospikeConfigSpec) (tlsName string, port *int32) {
	return GetTLSNameAndPort(aeroConf, ConfKeyNetworkAdmin)
}

func GetTLSNameAndPort(
	aeroConf *AerospikeConfigSpec, connectionType string,
) (tlsName string, port *int32) {
	if networkConfTmp, ok := aeroConf.Value[ConfKeyNetwork]; ok {
		networkConf := networkConfTmp.(map[string]interface{})
		if _, ok := networkConf[connectionType]; !ok {
			return tlsName, port
		}

		connConf := networkConf[connectionType].(map[string]interface{})
		if name, ok := connConf[ConfKeyTLSName]; ok {
			tlsName = name.(string)

			if tlsPort, tlsPortConfigured := connConf[ConfKeyTLSPort]; tlsPortConfigured {
				intPort := int32(tlsPort.(float64))
				port = &intPort
			}
		}
	}

	return tlsName, port
}

// GetNetworkTLSNames returns the set of TLS configuration names defined in network.tls.
func GetNetworkTLSNames(networkConf map[string]interface{}) sets.Set[string] {
	tlsNames := sets.Set[string]{}

	tlsConfList, ok := networkConf[ConfKeyNetworkTLS].([]interface{})
	if !ok {
		return tlsNames
	}

	for _, tlsConfInt := range tlsConfList {
		if tlsConf, ok := tlsConfInt.(map[string]interface{}); ok {
			if tlsName, ok := tlsConf[ConfKeyName].(string); ok {
				tlsNames.Insert(tlsName)
			}
		}
	}

	return tlsNames
}

func GetServicePort(aeroConf *AerospikeConfigSpec) *int32 {
	return GetPortFromConfig(aeroConf, ConfKeyNetworkService, ConfKeyPort)
}

func GetHeartbeatPort(aeroConf *AerospikeConfigSpec) *int32 {
	return GetPortFromConfig(aeroConf, ConfKeyNetworkHeartbeat, ConfKeyPort)
}

func GetFabricPort(aeroConf *AerospikeConfigSpec) *int32 {
	return GetPortFromConfig(aeroConf, ConfKeyNetworkFabric, ConfKeyPort)
}

func GetAdminPort(aeroConf *AerospikeConfigSpec) *int32 {
	return GetPortFromConfig(aeroConf, ConfKeyNetworkAdmin, ConfKeyPort)
}

func GetPortFromConfig(
	aeroConf *AerospikeConfigSpec, connectionType string, paramName string,
) *int32 {
	if networkConf, ok := aeroConf.Value[ConfKeyNetwork]; ok {
		if connectionConfig, ok := networkConf.(map[string]interface{})[connectionType]; ok {
			if port, ok := connectionConfig.(map[string]interface{})[paramName]; ok {
				intPort := int32(port.(float64))
				return &intPort
			}
		}
	}

	return nil
}

// GetIntType typecasts the numeric value to the supported type
func GetIntType(value interface{}) (int, error) {
	switch val := value.(type) {
	case int64:
		return int(val), nil
	case int:
		return val, nil
	case float64:
		return int(val), nil
	default:
		return 0, fmt.Errorf("value %v not valid int, int64 or float64", val)
	}
}

// GetMigrateFillDelay returns the migrate-fill-delay from the Aerospike configuration
func GetMigrateFillDelay(asConfig *AerospikeConfigSpec) (int, error) {
	if asConfig == nil {
		return 0, nil
	}

	serviceConfig, ok := asConfig.Value[ConfKeyService].(map[string]interface{})
	if !ok {
		return 0, nil
	}

	fillDelayIFace, exists := serviceConfig[ConfKeyMigrateFillDelay]
	if !exists {
		return 0, nil
	}

	fillDelay, err := GetIntType(fillDelayIFace)
	if err != nil {
		return 0, fmt.Errorf("migrate-fill-delay %v", err)
	}

	return fillDelay, nil
}

// IsClusterSCEnabled returns true if cluster has a sc namespace
func IsClusterSCEnabled(aeroCluster *AerospikeCluster) bool {
	// Look inside only 1st rack. SC namespaces should be same across all the racks
	rack := aeroCluster.Spec.RackConfig.Racks[0]

	nsList := rack.AerospikeConfig.Value[ConfKeyNamespace].([]interface{})
	for _, nsConfInterface := range nsList {
		isEnabled := IsNSSCEnabled(nsConfInterface.(map[string]interface{}))
		if isEnabled {
			return true
		}
	}

	return false
}

func IsNSSCEnabled(nsConf map[string]interface{}) bool {
	scEnabled, ok := nsConf[ConfKeyStrongConsistency]
	if !ok {
		return false
	}

	return scEnabled.(bool)
}

// GetBool returns the value of the given bool pointer. If the pointer is nil, it returns false.
func GetBool(boolPtr *bool) bool {
	return ptr.Deref(boolPtr, false)
}

// UsesNetworkLoadBalancer reports whether alternate access or TLS alternate access advertises the
// cluster network load balancer address.
// AKO creates a per-pod NodePort Service in that case even when multiPodPerHost is false.
func (p *AerospikeNetworkPolicy) UsesNetworkLoadBalancer() bool {
	if p == nil {
		return false
	}

	return p.AlternateAccessType == AerospikeNetworkTypeNetworkLoadBalancer ||
		p.TLSAlternateAccessType == AerospikeNetworkTypeNetworkLoadBalancer
}

// GetDefaultPasswordFilePath returns the default-password-fille path if configured.
func GetDefaultPasswordFilePath(aerospikeConfigSpec *AerospikeConfigSpec) *string {
	aerospikeConfig := aerospikeConfigSpec.Value

	// Get security config.
	securityConfTmp, ok := aerospikeConfig[ConfKeySecurity]
	if !ok {
		return nil
	}

	securityConf, ok := securityConfTmp.(map[string]interface{})
	if !ok {
		// Should never happen.
		return nil
	}

	// Get password file.
	passFileTmp, ok := securityConf[confKeySecurityDefaultPasswordFile]
	if !ok {
		return nil
	}

	passFile := passFileTmp.(string)

	return &passFile
}

func DistributeItems(totalItems, totalGroups int32) []int32 {
	itemsPerGroup, extraItems := totalItems/totalGroups, totalItems%totalGroups

	// Distributing nodes in given racks
	var topology []int32

	for groupIdx := int32(0); groupIdx < totalGroups; groupIdx++ {
		itemsForThisGroup := itemsPerGroup
		if groupIdx < extraItems {
			itemsForThisGroup++
		}

		topology = append(topology, itemsForThisGroup)
	}

	return topology
}

// GetNamespaceNamesFromConfig returns every namespace name in one aerospikeConfig.
func GetNamespaceNamesFromConfig(aerospikeConfig map[string]interface{}) []string {
	namespaces, ok := aerospikeConfig[ConfKeyNamespace].([]interface{})
	if !ok {
		return nil
	}

	var result []string

	for _, ns := range namespaces {
		nsConf, ok := ns.(map[string]interface{})
		if !ok {
			continue
		}

		if name, ok := nsConf[ConfKeyName].(string); ok && name != "" {
			result = append(result, name)
		}
	}

	return result
}

// GetAllNamespaceNames collects all unique plain namespace names across every rack in the spec.
func GetAllNamespaceNames(spec *AerospikeClusterSpec) sets.Set[string] {
	nsNames := make(sets.Set[string])

	for idx := range spec.RackConfig.Racks {
		nsNames.Insert(GetNamespaceNamesFromConfig(spec.RackConfig.Racks[idx].AerospikeConfig.Value)...)
	}

	return nsNames
}

func GetAllPodNames(pods map[string]AerospikePodStatus) sets.Set[string] {
	podNames := make(sets.Set[string])

	for podName := range pods {
		podNames.Insert(podName)
	}

	return podNames
}

// GetImageVersion extracts the Aerospike version from a container image.
// The implementation extracts the image tag and find the longest string from
// it that is a version string.
// Note: The behaviour should match the operator's python implementation in
// init container extracting version.
func GetImageVersion(imageStr string) (string, error) {
	_, _, version := ParseDockerImageTag(imageStr)

	if version == "" || strings.EqualFold(version, "latest") {
		return "", fmt.Errorf(
			"image version is mandatory for image: %v", imageStr,
		)
	}

	// Ignore special prefixes and suffixes.
	matches := versionRegex.FindAllString(version, -1)
	if len(matches) < 1 {
		return "", fmt.Errorf(
			"invalid image version format: %v", version,
		)
	}

	longest := 0

	for i := range matches {
		if len(matches[i]) >= len(matches[longest]) {
			longest = i
		}
	}

	return matches[longest], nil
}

func IsClientCertConfigured(certSpec *AerospikeOperatorClientCertSpec) bool {
	return (certSpec.SecretCertSource != nil && certSpec.SecretCertSource.ClientCertFilename != "") ||
		(certSpec.CertPathInOperator != nil && certSpec.CertPathInOperator.ClientCertPath != "")
}

// GetVolumeForAerospikePath returns volume defined for given path for Aerospike server container.
func GetVolumeForAerospikePath(storage *AerospikeStorageSpec, path string) *VolumeSpec {
	var matchedVolume *VolumeSpec

	for idx := range storage.Volumes {
		volume := &storage.Volumes[idx]
		if volume.Aerospike != nil && IsPathParentOrSame(
			volume.Aerospike.Path, path,
		) {
			if matchedVolume == nil || matchedVolume.Aerospike.Path < volume.Aerospike.Path {
				matchedVolume = volume
			}
		}
	}

	return matchedVolume
}

// IsPathParentOrSame indicates if dir1 is a parent or same as dir2.
func IsPathParentOrSame(dir1, dir2 string) bool {
	if relPath, err := filepath.Rel(dir1, dir2); err == nil {
		// If dir1 is not a parent directory then relative path will have to climb up directory hierarchy of dir1.
		return !strings.HasPrefix(relPath, "..")
	}

	// Paths are unrelated.
	return false
}

// IsFederal indicates if the image is a federal image.
func IsFederal(image string) bool {
	return strings.Contains(strings.ToLower(image), "federal")
}

// IsUBIImage indicates if the image is a UBI enterprise image, e.g. aerospike/aerospike-server-enterprise-ubi:8.2.1.0.
// Only the last part of the repository name is checked, so the registry and path can't match.
func IsUBIImage(image string) bool {
	_, name, _ := ParseDockerImageTag(image)

	// Drop a digest, e.g. repo@sha256:...
	name, _, _ = strings.Cut(name, "@")
	repo := name[strings.LastIndex(name, "/")+1:]

	return strings.HasSuffix(strings.ToLower(repo), UBIRepoSuffix)
}

// IsFIPSEnforced indicates if service.enforce-fips is true in the rack configs.
// The webhook requires the same enforce-fips value in all racks.
// Rack configs hold the cluster config merged with the rack overrides.
// The cluster config is checked only when there are no racks.
// Such nodes run in FIPS mode, where the server rejects password logins.
func IsFIPSEnforced(spec *AerospikeClusterSpec) bool {
	configs := make([]map[string]interface{}, 0, len(spec.RackConfig.Racks)+1)

	for idx := range spec.RackConfig.Racks {
		configs = append(configs, spec.RackConfig.Racks[idx].AerospikeConfig.Value)
	}

	if len(configs) == 0 && spec.AerospikeConfig != nil {
		configs = append(configs, spec.AerospikeConfig.Value)
	}

	for _, config := range configs {
		serviceConf, ok := config[ConfKeyService].(map[string]interface{})
		if !ok {
			continue
		}

		if enforce, _ := serviceConf[ConfKeyEnforceFIPS].(bool); enforce {
			return true
		}
	}

	return false
}

func GetClientAuthMode(authMode AerospikeAuthMode) as.AuthMode {
	switch authMode {
	case AerospikeAuthModeInternal:
		return as.AuthModeInternal
	case AerospikeAuthModePKIOnly:
		return as.AuthModePKI
	default:
		return as.AuthModeInternal
	}
}

func IsAuthModeInternal(authMode AerospikeAuthMode) bool {
	return authMode == AerospikeAuthModeInternal || authMode == ""
}

// GetNamespaceDataSize returns a namespace's storage-engine data-size in bytes.
func GetNamespaceDataSize(namespaceConf map[string]interface{}) (size int, ok bool) {
	storageConf, ok := namespaceConf[ConfKeyStorageEngine].(map[string]interface{})
	if !ok {
		return 0, false
	}

	sizeIface, ok := storageConf[ConfKeyDataSize]
	if !ok {
		return 0, false
	}

	size, err := GetIntType(sizeIface)
	if err != nil {
		return 0, false
	}

	return size, true
}

// GetInMemoryNsDataSizes maps namespace name to storage-engine data-size, for pure in-memory namespaces only
func GetInMemoryNsDataSizes(aerospikeConfig map[string]interface{}) map[string]int {
	nsList, ok := aerospikeConfig[ConfKeyNamespace].([]interface{})
	if !ok {
		return nil
	}

	sizes := make(map[string]int, len(nsList))

	for _, nsIface := range nsList {
		nsConf, ok := nsIface.(map[string]interface{})
		if !ok {
			continue
		}

		name, ok := nsConf[ConfKeyName].(string)
		if !ok {
			continue
		}

		if size, ok := GetNamespaceDataSize(nsConf); ok {
			sizes[name] = size
		}
	}

	return sizes
}
