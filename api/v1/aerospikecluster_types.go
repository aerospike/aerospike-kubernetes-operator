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

package v1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	lib "github.com/aerospike/aerospike-management-lib"
)

// +kubebuilder:validation:Enum=InProgress;Completed;Error
type AerospikeClusterPhase string

// These are the valid phases of Aerospike cluster.
const (
	// AerospikeClusterInProgress means the Aerospike cluster CR is being reconciled and operations are in-progress state.
	// This phase denotes that changes are gradually rolling out to the cluster.
	// For example, when the Aerospike server version is upgraded in CR, then InProgress phase is set until the upgrade
	// is completed.
	AerospikeClusterInProgress AerospikeClusterPhase = "InProgress"

	// AerospikeClusterCompleted means the Aerospike cluster CR has been reconciled. This phase denotes that the cluster
	// has been deployed/upgraded successfully and is ready to use.
	// For example, when the Aerospike server version is upgraded in CR, then Completed phase is set after the upgrade is
	// completed.
	AerospikeClusterCompleted AerospikeClusterPhase = "Completed"

	// AerospikeClusterError means the Aerospike cluster operation is in error state because of some reason like
	// misconfiguration, infra issues, etc.
	// For example, when the Aerospike server version is upgraded in CR, then Error phase is set if the upgrade fails
	// due to the wrong image issue, etc.
	AerospikeClusterError AerospikeClusterPhase = "Error"
)

// AerospikeClusterConditionType is the type for AerospikeCluster status conditions.
type AerospikeClusterConditionType string

const (
	// AerospikeClusterConditionReady indicates the operator has successfully applied the
	// current spec. It reflects reconcile outcome, not cluster health: a cluster that is
	// serving traffic normally still reports Ready=False while an operation is in flight,
	// and the Reason names the stage that is running or that failed.
	AerospikeClusterConditionReady AerospikeClusterConditionType = "Ready"

	// AerospikeClusterConditionScalingUp indicates the operator is adding pods to at least
	// one rack. Rack-scoped: a rack redistribution or revision migration can set this with
	// spec.size unchanged, and ScalingDown may be True at the same time for another rack.
	AerospikeClusterConditionScalingUp AerospikeClusterConditionType = "ScalingUp"

	// AerospikeClusterConditionScalingDown indicates the operator is removing pods from at
	// least one rack. Rack-scoped in the same way as ScalingUp.
	AerospikeClusterConditionScalingDown AerospikeClusterConditionType = "ScalingDown"

	// AerospikeClusterConditionUpgrading indicates the operator is updating the image on at
	// least one rack.
	AerospikeClusterConditionUpgrading AerospikeClusterConditionType = "Upgrading"

	// AerospikeClusterConditionRollingRestart indicates the operator is restarting pods on at
	// least one rack for config changes that cannot be applied dynamically.
	AerospikeClusterConditionRollingRestart AerospikeClusterConditionType = "RollingRestart"

	// AerospikeClusterConditionRackRevisionRollingOut indicates the operator is migrating at least one
	// rack to a new revision: a StatefulSet for the new revision is created and the old one is
	// drained. Reported separately from RollingRestart because the guarantees differ — the pods
	// are not restarted in place, they get new PVCs and new identities and the data is rebuilt.
	AerospikeClusterConditionRackRevisionRollingOut AerospikeClusterConditionType = "RackRevisionRollingOut"

	// AerospikeClusterConditionPaused indicates reconciliation has been suspended
	// via spec.paused=true. True = paused, False = actively reconciling.
	AerospikeClusterConditionPaused AerospikeClusterConditionType = "Paused"
)

// Reason constants for AerospikeCluster status conditions.
const (
	// Ready reasons
	AerospikeClusterReasonReconcileComplete = "ReconcileComplete"
	AerospikeClusterReasonReconciling       = "Reconciling"
	AerospikeClusterReasonReconcileFailed   = "ReconcileFailed"
	AerospikeClusterReasonInitializing      = "Initializing"
	AerospikeClusterReasonPausedByUser      = "PausedByUser"
	AerospikeClusterReasonTerminating       = "Terminating"

	// Paused reasons
	AerospikeClusterReasonNotPaused = "NotPaused"

	// ScalingUp / ScalingDown reasons
	AerospikeClusterReasonScalingUp      = "ScalingUp"
	AerospikeClusterReasonNotScalingUp   = "NotScalingUp"
	AerospikeClusterReasonScalingDown    = "ScalingDown"
	AerospikeClusterReasonNotScalingDown = "NotScalingDown"

	// Upgrading reasons
	AerospikeClusterReasonUpgrading    = "Upgrading"
	AerospikeClusterReasonNotUpgrading = "NotUpgrading"

	// RollingRestart reasons
	AerospikeClusterReasonRollingRestart    = "RollingRestart"
	AerospikeClusterReasonNotRollingRestart = "NotRollingRestart"

	// RackRevisionRollingOut reasons
	AerospikeClusterReasonRackRevisionRollingOut    = "RackRevisionRollingOut"
	AerospikeClusterReasonNotRackRevisionRollingOut = "NotRackRevisionRollingOut"

	// Reasons set on Ready=False when a reconcile fails. Each one names the reconcile stage
	// that failed. They are used instead of the generic ReconcileFailed so that a consumer can tell
	// which stage broke by reading the Reason alone, without parsing the condition message.
	// ReconcileFailed stays as the fallback for a failure that no stage claimed.
	//
	// A failure does not reset the operation conditions, so the failing stage and the operation
	// it was serving are both readable: Ready=False/RackReconcileFailed together with
	// Upgrading=True says the upgrade is the operation that failed.
	AerospikeClusterReasonClusterSetupFailed     = "ClusterSetupFailed"
	AerospikeClusterReasonRackReconcileFailed    = "RackReconcileFailed"
	AerospikeClusterReasonACLReconcileFailed     = "AccessControlReconcileFailed"
	AerospikeClusterReasonPDBReconcileFailed     = "PodDisruptionBudgetReconcileFailed"
	AerospikeClusterReasonServiceReconcileFailed = "ServiceReconcileFailed"
	AerospikeClusterReasonStatusUpdateFailed     = "StatusUpdateFailed"

	// AerospikeClusterReasonPodStateFetchFailed covers the stages that only read Pod state from
	// the Kubernetes API: listing Pods and building the per-Pod info connection targets from
	// their status.
	AerospikeClusterReasonPodStateFetchFailed = "PodStateFetchFailed"

	// Asinfo command based failure reasons
	AerospikeClusterReasonQuiesceUndoFailed = "QuiesceUndoFailed"
	AerospikeClusterReasonReclusterFailed   = "ReclusterFailed"
	AerospikeClusterReasonRosterSetFailed   = "RosterSetFailed"
	AerospikeClusterReasonMFDSetFailed      = "MigrateFillDelaySetFailed"
)

// +kubebuilder:validation:Enum=Failed;PartiallyFailed;""
type DynamicConfigUpdateStatus string

const (
	Failed          DynamicConfigUpdateStatus = "Failed"
	PartiallyFailed DynamicConfigUpdateStatus = "PartiallyFailed"
	Empty           DynamicConfigUpdateStatus = ""
)

// +kubebuilder:validation:Enum=Internal;PKIOnly
type AerospikeAuthMode string

const (
	// AerospikeAuthModeInternal indicates that Internal auth mode is enabled for the user.
	// This mode allows user to use password or PKI based authentication.
	AerospikeAuthModeInternal AerospikeAuthMode = "Internal"
	// AerospikeAuthModePKIOnly indicates that PKIOnly auth mode is enabled for the user.
	// This mode disables password-based authentication for the user
	// Once set, it cannot be reverted to Internal auth mode.
	AerospikeAuthModePKIOnly AerospikeAuthMode = "PKIOnly"
)

// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// AerospikeClusterSpec defines the desired state of AerospikeCluster
// +k8s:openapi-gen=true
type AerospikeClusterSpec struct { //nolint:govet // for readability
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "operator-sdk generate k8s" to regenerate code after modifying this file
	// Adds custom validation using kubebuilder tags: https://book-v1.book.kubebuilder.io/beyond_basics/generating_crd.html

	// Aerospike cluster size
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Cluster Size"
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=256
	Size int32 `json:"size"`

	// Aerospike server image
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Server Image"
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// MaxUnavailable is the percentage/number of pods that can be allowed to go down or unavailable before application
	// disruption. This value is used to create PodDisruptionBudget. Defaults to 1.
	// Refer Aerospike documentation for more details.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Max Unavailable"
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// Disable the PodDisruptionBudget creation for the Aerospike cluster.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Disable PodDisruptionBudget"
	// +optional
	DisablePDB *bool `json:"disablePDB,omitempty"`

	// Storage specify persistent storage to use for the Aerospike pods
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Storage"
	// +optional
	Storage AerospikeStorageSpec `json:"storage,omitempty"`

	// Has the Aerospike roles and users definitions. Required if aerospike cluster security is enabled.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Access Control"
	// +optional
	AerospikeAccessControl *AerospikeAccessControlSpec `json:"aerospikeAccessControl,omitempty"`

	// Sets config in aerospike.conf file. Other configs are taken as default
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Aerospike Server Configuration"
	// +kubebuilder:pruning:PreserveUnknownFields
	AerospikeConfig *AerospikeConfigSpec `json:"aerospikeConfig"`

	// EnableDynamicConfigUpdate enables dynamic config update flow of the operator.
	// If enabled, operator will try to update the Aerospike config dynamically.
	// In case of inconsistent state during dynamic config update, operator falls back to rolling restart.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Enable Dynamic Config Update"
	// +optional
	EnableDynamicConfigUpdate *bool `json:"enableDynamicConfigUpdate,omitempty"`

	// ValidationPolicy controls validation of the Aerospike cluster resource.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Validation Policy"
	// +kubebuilder:default={skipWorkDirValidate:false}
	// +optional
	ValidationPolicy *ValidationPolicySpec `json:"validationPolicy,omitempty"`

	// RackConfig Configures the operator to deploy rack aware Aerospike cluster.
	// Pods will be deployed in given racks based on given configuration
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Rack Config"
	// +optional
	RackConfig RackConfig `json:"rackConfig,omitempty"`

	// AerospikeNetworkPolicy specifies how clients and tools access the Aerospike cluster.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Aerospike Network Policy"
	// +optional
	AerospikeNetworkPolicy AerospikeNetworkPolicy `json:"aerospikeNetworkPolicy,omitempty"`

	// Certificates to connect to Aerospike.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Operator Client Cert"
	// +optional
	OperatorClientCertSpec *AerospikeOperatorClientCertSpec `json:"operatorClientCert,omitempty"`

	// Specify additional configuration for the Aerospike pods
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Pod Configuration"
	// +optional
	PodSpec AerospikePodSpec `json:"podSpec,omitempty"`

	// SeedsFinderServices creates additional Kubernetes service that allow
	// clients to discover Aerospike cluster nodes.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Seeds Finder Services"
	// +optional
	SeedsFinderServices SeedsFinderServices `json:"seedsFinderServices,omitempty"`

	// HeadlessService defines additional configuration parameters for the headless service created to discover
	// Aerospike Cluster nodes
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Headless Service"
	// +optional
	HeadlessService ServiceSpec `json:"headlessService,omitempty"`

	// PodService defines additional configuration parameters for the pod service created to expose the
	// Aerospike Cluster nodes outside the Kubernetes cluster. This service is only created when
	// `aerospikeNetworkPolicy` is 'networkLoadBalancer' or
	// `multiPodPerHost` is set to `true` and `aerospikeNetworkPolicy` has one of the network types:
	// 'hostInternal', 'hostExternal', 'configuredIP'
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Pod Service"
	// +optional
	PodService ServiceSpec `json:"podService,omitempty"`

	// RosterNodeBlockList is a list of blocked nodeIDs from roster in a strong-consistency setup
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Roster Node BlockList"
	// +optional
	RosterNodeBlockList []string `json:"rosterNodeBlockList,omitempty"`

	// K8sNodeBlockList is a list of Kubernetes nodes which are not used for Aerospike pods. Pods are not scheduled on
	// these nodes. Pods are migrated from these nodes if already present. This is useful for the maintenance of
	// Kubernetes nodes.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Kubernetes Node BlockList"
	// +kubebuilder:validation:MinItems:=1
	// +optional
	K8sNodeBlockList []string `json:"k8sNodeBlockList,omitempty"`

	// Paused flag is used to pause the reconciliation for the AerospikeCluster.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Pause Reconcile"
	// +optional
	Paused *bool `json:"paused,omitempty"`

	// IgnoreSidecarFailure controls whether cluster operations are blocked when a
	// sidecar container is failing but the Aerospike server container is still running.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Ignore Sidecar Failure"
	// +optional
	IgnoreSidecarFailure *bool `json:"ignoreSidecarFailure,omitempty"`

	// Operations is a list of on-demand operations to be performed on the Aerospike cluster.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Operations"
	// +kubebuilder:validation:MaxItems:=1
	// +optional
	Operations []OperationSpec `json:"operations,omitempty"`

	// PreviewFeatures is a list of Aerospike server preview feature names to enable via the
	// --preview startup flag. Config gated behind a preview feature makes the server fail at
	// startup if the flag is not present. A feature that has graduated to GA must not be listed:
	// "index-checkpoint" is a preview feature in server 8.2.0 only, and is GA from 8.2.1.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Preview Features"
	// +optional
	PreviewFeatures []string `json:"previewFeatures,omitempty"`

	// EnableRackIDOverride enables dynamic allocation of rack IDs to pods after they get scheduled.
	// When enabled, the operator checks for the existence of the
	// aerospike.com/override-rack-id annotation in the pod. When a pod has this annotation is
	// rescheduled and the annotation is added or updated again, the reconciler updates
	// the roster accordingly. Manual annotation changes on a running pod without
	// a restart have no effect and do not trigger any reconciliation.
	// AKO does not manage pod distribution across racks, which may result in skewed rack. Use with caution.
	// This feature requires a single rack configuration (multiple racks are not allowed when enabled).
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Enable Rack ID Override"
	// +optional
	EnableRackIDOverride *bool `json:"enableRackIDOverride,omitempty"`

	// RestartStrategy configures transient operator behaviour applied around a rolling pod restart
	// or upgrade.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Restart Strategy"
	// +optional
	RestartStrategy *RestartStrategy `json:"restartStrategy,omitempty"`
}

// RestartStrategy configures transient operator behaviour applied around a rolling pod restart or
// upgrade.
type RestartStrategy struct {
	// OverrideMigrateFillDelay is the duration in seconds that AKO temporarily sets as the
	// migrate-fill-delay on the Aerospike cluster before restarting pods. This delays fill migration
	// while a pod is down, giving the cluster time to avoid unnecessary data movement
	// during short maintenance windows. Once the pod restarts and rejoins the cluster, AKO
	// resets migrate-fill-delay to 0 so that rebalancing can proceed immediately.
	// This field only takes effect when a pod restart (not a warm restart) is required.
	// This settings is applied dynamically before the first pod is taken down and
	// reverted once all pods have rejoined; they are never written to aerospike.conf.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Override Migrate Fill Delay"
	// +optional
	OverrideMigrateFillDelay *uint32 `json:"overrideMigrateFillDelay,omitempty"`
}

// GetOverrideMigrateFillDelay returns OverrideMigrateFillDelay or 0 when the receiver or the field is nil.
func (rs *RestartStrategy) GetOverrideMigrateFillDelay() uint32 {
	if rs == nil || rs.OverrideMigrateFillDelay == nil {
		return 0
	}

	return *rs.OverrideMigrateFillDelay
}

type OperationKind string

const (
	// OperationWarmRestart is the on-demand operation that leads to the warm restart of the aerospike pods
	// (Restarting ASD in the pods). https://aerospike.com/docs/cloud/kubernetes/operator/Warm-restart
	OperationWarmRestart OperationKind = "WarmRestart"

	// OperationPodRestart is the on-demand operation that leads to the restart of aerospike pods.
	OperationPodRestart OperationKind = "PodRestart"
)

type OperationSpec struct {
	// Kind is the type of operation to be performed on the Aerospike cluster.
	// +kubebuilder:validation:Enum=WarmRestart;PodRestart
	Kind OperationKind `json:"kind"`

	// ID is the unique identifier for the operation. It is used by the operator to track the operation.
	// +kubebuilder:validation:MaxLength=20
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`

	// PodList is the list of pods on which the operation is to be performed.
	// +optional
	PodList []string `json:"podList,omitempty"`
}

type SeedsFinderServices struct {
	// LoadBalancer created to discover Aerospike Cluster nodes from outside of
	// Kubernetes cluster.
	// +optional
	LoadBalancer *LoadBalancerSpec `json:"loadBalancer,omitempty"`
}

// LoadBalancerSpec contains specification for Service with type LoadBalancer.
// +k8s:openapi-gen=true
type LoadBalancerSpec struct { //nolint:govet // for readability
	// +kubebuilder:validation:Enum=Local;Cluster
	// +optional
	ExternalTrafficPolicy corev1.ServiceExternalTrafficPolicy `json:"externalTrafficPolicy,omitempty"`

	// +patchStrategy=merge
	// +optional
	Annotations map[string]string `json:"annotations,omitempty" patchStrategy:"merge"`

	// The name of the port exposed on load balancer service.
	// +optional
	PortName string `json:"portName,omitempty"`

	// Port Exposed port on load balancer. If not specified TargetPort is used.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// TargetPort Target port. If not specified the tls-port of network.service stanza is used from Aerospike config.
	// If there is no tls port configured then regular port from network.service is used.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	// +optional
	TargetPort int32 `json:"targetPort,omitempty"`

	// +optional
	LoadBalancerSourceRanges []string `json:"loadBalancerSourceRanges,omitempty" patchStrategy:"merge"`

	// IPFamilyPolicy of the load balancer Service. Defaults to SingleStack. PreferDualStack adds IPv6 on a
	// dual-stack K8s cluster, where the cloud load balancer supports it; RequireDualStack also rejects a
	// single-stack one.
	// +kubebuilder:validation:Enum=SingleStack;PreferDualStack;RequireDualStack
	// +optional
	IPFamilyPolicy corev1.IPFamilyPolicy `json:"ipFamilyPolicy,omitempty"`
}

// ServiceSpec contains specification customizations for a Kubernetes service.
// +k8s:openapi-gen=true
type ServiceSpec struct {
	// +patchStrategy=merge
	// +optional
	Metadata AerospikeObjectMeta `json:"metadata,omitempty"`
}

type AerospikeOperatorClientCertSpec struct { //nolint:govet // for readability
	// If specified, this name will be added to tls-authenticate-client list by the operator
	// +optional
	TLSClientName string `json:"tlsClientName,omitempty"`

	AerospikeOperatorCertSource `json:",inline"`
}

// AerospikeOperatorCertSource Represents the source of Aerospike ClientCert for Operator.
// Only one of its members may be specified.
type AerospikeOperatorCertSource struct {
	// +optional
	SecretCertSource *AerospikeSecretCertSource `json:"secretCertSource,omitempty"`

	// +optional
	CertPathInOperator *AerospikeCertPathInOperatorSource `json:"certPathInOperator,omitempty"`
}

type CaCertsSource struct {
	SecretName string `json:"secretName"`

	// Deprecated: Cross-namespace secret reference is deprecated. Omit this field; secret must be in the same
	// namespace as the AerospikeCluster. Specifying secretNamespace will produce an admission warning.
	// This will be blocked in future versions.
	// +optional
	SecretNamespace string `json:"secretNamespace,omitempty"`
}

type AerospikeSecretCertSource struct {
	// +optional
	CaCertsSource *CaCertsSource `json:"caCertsSource,omitempty"`

	SecretName string `json:"secretName"`

	// Deprecated: Cross-namespace secret reference is deprecated. Omit this field; secret must be in the same
	// namespace as the AerospikeCluster. Specifying secretNamespace will produce an admission warning.
	// This will be blocked in future versions.
	// +optional
	SecretNamespace string `json:"secretNamespace,omitempty"`

	// +optional
	CaCertsFilename string `json:"caCertsFilename,omitempty"`

	// +optional
	ClientCertFilename string `json:"clientCertFilename,omitempty"`

	// +optional
	ClientKeyFilename string `json:"clientKeyFilename,omitempty"`
}

// AerospikeCertPathInOperatorSource contain configuration for certificates used by operator to connect to aerospike
// cluster.
// All paths are on operator's filesystem.
type AerospikeCertPathInOperatorSource struct {
	// +optional
	CaCertsPath string `json:"caCertsPath,omitempty"`

	// +optional
	ClientCertPath string `json:"clientCertPath,omitempty"`

	// +optional
	ClientKeyPath string `json:"clientKeyPath,omitempty"`
}

type AerospikeObjectMeta struct {
	// Key - Value pair that may be set by external tools to store and retrieve arbitrary metadata
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Key - Value pairs that can be used to organize and categorize scope and select objects
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// AerospikePodSpec contain configuration for created Aerospike cluster pods.
type AerospikePodSpec struct { //nolint:govet // for readability
	// AerospikeContainerSpec configures the aerospike-server container
	// created by the operator.
	// +optional
	AerospikeContainerSpec AerospikeContainerSpec `json:"aerospikeContainer,omitempty"`
	// AerospikeInitContainerSpec configures the aerospike-init container
	// created by the operator.
	// +optional
	AerospikeInitContainerSpec *AerospikeInitContainerSpec `json:"aerospikeInitContainer,omitempty"`

	// MetaData to add to the pod.
	// +optional
	AerospikeObjectMeta AerospikeObjectMeta `json:"metadata,omitempty"`

	// Sidecars to add to the pod.
	// +optional
	Sidecars []corev1.Container `json:"sidecars,omitempty"`

	// InitContainers to add to the pods.
	// To control the sequence of custom init containers relative to "aerospike-init" init container, include a placeholder
	// container with name "aerospike-init" at the desired position. Only the name field is required for the placeholder;
	// all other fields will be ignored and replaced with the actual "aerospike-init" init container configuration.
	// If no placeholder is found, all custom init containers will be placed after "aerospike-init" (backward compatible).
	// +optional
	InitContainers []corev1.Container `json:"initContainers,omitempty"`

	// SchedulingPolicy controls pods placement on Kubernetes nodes.
	SchedulingPolicy `json:",inline"`

	// If set true then multiple pods can be created per Kubernetes Node.
	// This will create a NodePort service for each Pod if aerospikeNetworkPolicy defined
	// has one of the network types: 'hostInternal', 'hostExternal', 'configuredIP'
	// NodePort, as the name implies, opens a specific port on all the Kubernetes Nodes ,
	// and any traffic that is sent to this port is forwarded to the service.
	// Here service picks a random port in range (30000-32767), so these port should be open.
	//
	// If set false then only single pod can be created per Kubernetes Node.
	// This will create Pods using hostPort setting.
	// The container port will be exposed to the external network at <hostIP>:<hostPort>,
	// where the hostIP is the IP address of the Kubernetes Node where the container is running and
	// the hostPort is the port requested by the user.
	// +optional
	MultiPodPerHost *bool `json:"multiPodPerHost,omitempty"`

	// HostNetwork enables host networking for the pod.
	// To enable hostNetwork multiPodPerHost must be false.
	// +optional
	HostNetwork bool `json:"hostNetwork,omitempty"`

	// DnsPolicy same as https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/#pod-s-dns-policy.
	// If hostNetwork is true and policy is not specified, it defaults to ClusterFirstWithHostNet
	// +optional
	InputDNSPolicy *corev1.DNSPolicy `json:"dnsPolicy,omitempty"`

	// Effective value of the DNSPolicy
	// +optional
	DNSPolicy corev1.DNSPolicy `json:"effectiveDNSPolicy,omitempty"`

	// DNSConfig defines the DNS parameters of a pod in addition to those generated from DNSPolicy.
	// This is required field when dnsPolicy is set to `None`
	// +optional
	DNSConfig *corev1.PodDNSConfig `json:"dnsConfig,omitempty"`

	// SecurityContext holds pod-level security attributes and common container settings.
	// Optional: Defaults to empty.  See type description for default values of each field.
	// +optional
	SecurityContext *corev1.PodSecurityContext `json:"securityContext,omitempty"`

	// ImagePullSecrets is an optional list of references to secrets in the same namespace to use for pulling any of
	// the images used by this PodSpec.
	// More info: https://kubernetes.io/docs/concepts/containers/images#specifying-imagepullsecrets-on-a-pod
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`
}

type AerospikeContainerSpec struct {
	// SecurityContext that will be added to aerospike-server container created by operator.
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`

	// Define resources requests and limits for Aerospike Server Container.
	// Please contact aerospike for proper sizing exercise
	// Only Memory and Cpu resources can be given
	// Resources.Limits should be more than Resources.Requests.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

type AerospikeInitContainerSpec struct { //nolint:govet // for readability
	// ImageRegistry is the name of image registry for aerospike-init container image
	// ImageRegistry, e.g. docker.io, redhat.access.com
	// +optional
	ImageRegistry string `json:"imageRegistry,omitempty"`

	// ImageRegistryNamespace is the name of namespace in registry for aerospike-init container image
	// +optional
	ImageRegistryNamespace *string `json:"imageRegistryNamespace,omitempty"`

	// ImageNameAndTag is the name:tag of aerospike-init container image
	// +optional
	ImageNameAndTag string `json:"imageNameAndTag,omitempty"`

	// SecurityContext that will be added to aerospike-init container created by operator.
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`

	// Define resources requests and limits for Aerospike init Container.
	// Only Memory and Cpu resources can be given
	// Resources.Limits should be more than Resources.Requests.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// RackPodSpec provides rack specific overrides to the global pod spec.
type RackPodSpec struct {
	// SchedulingPolicy overrides for this rack.
	SchedulingPolicy `json:",inline"`
}

// SchedulingPolicy controls pod placement on Kubernetes nodes.
type SchedulingPolicy struct { //nolint:govet // for readability
	// Affinity rules for pod placement.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// Tolerations for this pod.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// NodeSelector constraints for this pod.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
}

// RevisionUpdateStrategyType is how a rack revision change replaces pods.
// +kubebuilder:validation:Enum=ScaleDownFirst;ScaleUpFirst
type RevisionUpdateStrategyType string

const (
	// RevisionUpdateScaleDownFirst removes a batch of old-revision pods before adding
	// new-revision pods. One rack at a time. This is the default.
	RevisionUpdateScaleDownFirst RevisionUpdateStrategyType = "ScaleDownFirst"

	// RevisionUpdateScaleUpFirst adds a batch of new-revision pods, waits for them to be
	// ready, then removes that many old-revision pods. One rack at a time.
	RevisionUpdateScaleUpFirst RevisionUpdateStrategyType = "ScaleUpFirst"
)

// IsScaleUpFirst reports whether a revision change adds new pods before removing old ones.
func (s RevisionUpdateStrategyType) IsScaleUpFirst() bool {
	return s == RevisionUpdateScaleUpFirst
}

// RevisionUpdateStrategy configures how a rack revision change replaces pods.
type RevisionUpdateStrategy struct {
	// BatchSize is the number or percentage of pods per rack replaced in one step of a rack
	// revision change. A percentage is of the rack's target size, rounded up.
	// When unset: ScaleDownFirst uses rollingUpdateBatchSize, so existing clusters keep their
	// batch size; ScaleUpFirst uses 1.
	// With only AP namespaces it is allowed with any number of racks. With a strong-consistency
	// namespace it follows the rules of rollingUpdateBatchSize: two or more racks, and every
	// namespace rack-enabled and configured in more than one rack. Like rollingUpdateBatchSize,
	// it cannot be set when forceBlockFromRoster leaves only one rack in the roster.
	// +optional
	BatchSize *intstr.IntOrString `json:"batchSize,omitempty"`

	// Type is how a rack revision change replaces pods.
	// ScaleDownFirst (default): one rack at a time; a batch of old-revision pods is removed
	// before new-revision pods are added, so the rack dips below its target size.
	// ScaleUpFirst: one rack at a time; each step adds a batch of new-revision pods and, once
	// they are ready, removes that many old-revision pods. The rack never goes below its
	// target size. It needs spare CPU, memory, and volumes for the extra pods, and the
	// cluster briefly runs spec.size plus the batch, which must stay within the 256-node
	// Aerospike cluster limit.
	// +optional
	Type RevisionUpdateStrategyType `json:"type,omitempty"`
}

// RackConfig specifies all racks and related policies
type RackConfig struct { //nolint:govet // for readability
	// List of Aerospike namespaces for which rack feature will be enabled
	// +optional
	Namespaces []string `json:"namespaces,omitempty"`

	// Racks is the list of all racks
	// +nullable
	// +optional
	Racks []Rack `json:"racks,omitempty"`

	// RollingUpdateBatchSize is the percentage/number of rack pods that can be restarted simultaneously
	// +optional
	RollingUpdateBatchSize *intstr.IntOrString `json:"rollingUpdateBatchSize,omitempty"`

	// ScaleDownBatchSize is the percentage/number of rack pods that can be scaled down simultaneously
	// +optional
	ScaleDownBatchSize *intstr.IntOrString `json:"scaleDownBatchSize,omitempty"`

	// EnableParallelScaleDownAcrossRacks enables the cross-rack parallel quiesce during scale-down.
	// When true, the operator quiesces all scale-down candidate pods across all racks simultaneously
	// before deleting the pods per rack.
	// Disabled by default (nil / false).
	// +optional
	EnableParallelScaleDownAcrossRacks *bool `json:"enableParallelScaleDownAcrossRacks,omitempty"`

	// RevisionUpdateStrategy configures how a rack revision change replaces pods: its type and
	// the number of pods per rack in each step.
	// +optional
	RevisionUpdateStrategy *RevisionUpdateStrategy `json:"revisionUpdateStrategy,omitempty"`

	// MaxIgnorablePods is the maximum number/percentage of pending/failed pods in a rack that are ignored while
	// assessing cluster stability. Pods identified using this value are not considered part of the cluster.
	// Additionally, in SC mode clusters, these pods are removed from the roster.
	// This is particularly useful when some pods are stuck in pending/failed state due to any scheduling issues and
	// cannot be fixed by simply updating the CR.
	// It enables the operator to perform specific operations on the cluster, like changing Aerospike configurations,
	// without being hindered by these problematic pods.
	// Remember to set MaxIgnorablePods back to 0 once the required operation is done.
	// This makes sure that later on, all pods are properly counted when evaluating the cluster stability.
	// +optional
	MaxIgnorablePods *intstr.IntOrString `json:"maxIgnorablePods,omitempty"`
}

// GetRevisionUpdateStrategyType returns the rack revision update strategy, ScaleDownFirst when unset.
func (rc *RackConfig) GetRevisionUpdateStrategyType() RevisionUpdateStrategyType {
	if rc.RevisionUpdateStrategy == nil || rc.RevisionUpdateStrategy.Type == "" {
		return RevisionUpdateScaleDownFirst
	}

	return rc.RevisionUpdateStrategy.Type
}

// GetRevisionUpdateBatchCount resolves GetRevisionUpdateBatchSize against a rack's target:
// the number of pods per rack in one step of a revision change. A percentage rounds up, and
// the result is at least 1, so unset, 0 and small percentages all mean one pod.
func (rc *RackConfig) GetRevisionUpdateBatchCount(target int32) int32 {
	value, _ := intstr.GetScaledValueFromIntOrPercent(rc.GetRevisionUpdateBatchSize(), int(target), true)

	return max(int32(value), 1) //nolint:gosec // a pod count scaled from an int32 target
}

// HasRevisionUpdateBatchSize reports whether revisionUpdateStrategy.batchSize is set.
func (rc *RackConfig) HasRevisionUpdateBatchSize() bool {
	return rc.RevisionUpdateStrategy != nil && rc.RevisionUpdateStrategy.BatchSize != nil
}

// GetRevisionUpdateBatchSize returns the setting that sizes one step of a rack revision
// change: revisionUpdateStrategy.batchSize when set; otherwise rollingUpdateBatchSize for
// ScaleDownFirst, which keeps the batch size existing clusters already have; otherwise nil,
// which callers treat as one pod.
func (rc *RackConfig) GetRevisionUpdateBatchSize() *intstr.IntOrString {
	if rc.HasRevisionUpdateBatchSize() {
		return rc.RevisionUpdateStrategy.BatchSize
	}

	if rc.GetRevisionUpdateStrategyType().IsScaleUpFirst() {
		return nil
	}

	return rc.RollingUpdateBatchSize
}

// Rack specifies single rack config
type Rack struct { //nolint:govet // for readability
	// Identifier for the rack. Allowed range matches Aerospike namespace rack-id.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000000
	ID int `json:"id"`

	// Revision is a version identifier for this rack's specification, used to trigger controlled migrations
	// when rack configuration changes require new StatefulSets. Change this field when making changes
	// that cannot be applied in-place, such as storage updates that require pod recreation.
	// The revision is appended to the rack ID for Kubernetes resource naming (e.g., <cluster-name>-<rackID>-<revision>).
	// +optional
	Revision string `json:"revision,omitempty"`

	// Zone name for setting rack affinity. Rack pods will be deployed to given Zone
	// +optional
	Zone string `json:"zone,omitempty"`

	// Region name for setting rack affinity. Rack pods will be deployed to given Region
	// +optional
	Region string `json:"region,omitempty"`

	// RackLabel for setting rack affinity.
	// Rack pods will be deployed in k8s nodes having rackLabel {aerospike.com/rack-label: <rack-label>}
	// +optional
	RackLabel string `json:"rackLabel,omitempty"`

	// K8s Node name for setting rack affinity. Rack pods will be deployed in given k8s Node
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// AerospikeConfig overrides the common AerospikeConfig for this Rack. This is merged with global Aerospike config.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	InputAerospikeConfig *AerospikeConfigSpec `json:"aerospikeConfig,omitempty"`

	// Effective/operative Aerospike config. The resultant is a merge of rack Aerospike config and the global
	// Aerospike config
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	AerospikeConfig AerospikeConfigSpec `json:"effectiveAerospikeConfig,omitempty"`

	// Storage specify persistent storage to use for the pods in this rack. This value overwrites the global storage config
	// +optional
	InputStorage *AerospikeStorageSpec `json:"storage,omitempty"`

	// Effective/operative storage. The resultant is user input if specified else global storage
	// +optional
	Storage AerospikeStorageSpec `json:"effectiveStorage,omitempty"`

	// PodSpec to use for the pods in this rack. This value overwrites the global storage config
	// +optional
	InputPodSpec *RackPodSpec `json:"podSpec,omitempty"`

	// Effective/operative PodSpec. The resultant is user input if specified else global PodSpec
	// +optional
	PodSpec RackPodSpec `json:"effectivePodSpec,omitempty"`

	// ForceBlockFromRoster, when set to true, forcefully removes all nodes in this rack from the roster.
	// With this enabled, the operator ignores unavailable or dead partitions and proceeds with node removal.
	// Additionally, any failed or pending pods in this rack are also ignored during this process.
	// It may result in data loss. Use this with caution.
	// +optional
	ForceBlockFromRoster *bool `json:"forceBlockFromRoster,omitempty"`
}

// ValidationPolicySpec controls validation of the Aerospike cluster resource.
type ValidationPolicySpec struct {
	// skipWorkDirValidate validates that Aerospike work directory is mounted on a persistent file storage.
	// Defaults to false.
	// With the backup-restore preview feature, a non-persistent work directory loses the restore progress file
	// when a pod is recreated, and that node restarts its share of a strict restore from the beginning.
	// +optional
	SkipWorkDirValidate bool `json:"skipWorkDirValidate,omitempty"`

	// allowConfigSchemaFallback lets the operator validate a server version it has no config schema for
	// against the nearest lower schema of the same major version, for example 8.2.1 against 8.2.0.
	// A server version is epoch.major.minor.patch, so the fallback does not cross a major version:
	// 8.3.0 is not validated against 8.2.0.
	// It has no effect on a version that has its own schema. Use it only when the configuration
	// parameters this cluster sets are unchanged between the two versions.
	// Defaults to false.
	// +optional
	AllowConfigSchemaFallback bool `json:"allowConfigSchemaFallback,omitempty"`

	// Deprecated: SkipXdrDlogFileValidate is no longer in use. Setting this field will produce an admission
	// warning. This field will be blocked in future versions.
	SkipXdrDlogFileValidate bool `json:"skipXdrDlogFileValidate,omitempty"`
}

// AerospikeRoleSpec specifies an Aerospike database role and its associated privileges.
type AerospikeRoleSpec struct {
	// Name of this role.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Privileges granted to this role.
	// +listType=set
	Privileges []string `json:"privileges"`

	// Whitelist of host address allowed for this role.
	// +listType=set
	// +optional
	Whitelist []string `json:"whitelist,omitempty"`

	// ReadQuota specifies permitted rate of read records for current role (the value is in RPS)
	// +optional
	ReadQuota uint32 `json:"readQuota,omitempty"`

	// WriteQuota specifies permitted rate of write records for current role (the value is in RPS)
	// +optional
	WriteQuota uint32 `json:"writeQuota,omitempty"`
}

// AerospikeUserSpec specifies an Aerospike database user, the secret name for the password and, associated roles.
type AerospikeUserSpec struct {
	// AuthMode specifies an authentication mode (Internal or PKIOnly) enabled for the user.
	// +optional
	AuthMode AerospikeAuthMode `json:"authMode,omitempty"`

	// Name is the user's username.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// SecretName has secret info created by the user. User needs to create this secret from password literal.
	// It is a required field in case of 'Internal' AuthMode.
	// eg: kubectl create secret generic dev-db-secret --from-literal=password='password'
	// +optional
	SecretName string `json:"secretName,omitempty"`

	// Roles is the list of roles granted to the user.
	// +listType=set
	Roles []string `json:"roles"`
}

// AerospikeClientAdminPolicy specify the aerospike client admin policy for access control operations.
type AerospikeClientAdminPolicy struct {
	// Timeout for admin client policy in milliseconds.
	// +kubebuilder:validation:Minimum=0
	Timeout int `json:"timeout"`
}

// AerospikeAccessControlSpec specifies the roles and users to set up on the
// database fo access control.
type AerospikeAccessControlSpec struct {
	// +optional
	AdminPolicy *AerospikeClientAdminPolicy `json:"adminPolicy,omitempty"`

	// Roles is the set of roles to allow on the Aerospike cluster.
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	// +optional
	Roles []AerospikeRoleSpec `json:"roles,omitempty" patchStrategy:"merge" patchMergeKey:"name"`

	// Users is the set of users to allow on the Aerospike cluster.
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	Users []AerospikeUserSpec `json:"users" patchStrategy:"merge" patchMergeKey:"name"`
}

// AerospikeVolumeMethod specifies how block volumes should be initialized.
// +k8s:openapi-gen=true
type AerospikeVolumeMethod string

const (
	// AerospikeVolumeMethodNone specifies the block volume should not be initialized.
	AerospikeVolumeMethodNone AerospikeVolumeMethod = "none"

	// AerospikeVolumeMethodDD specifies the block volume should be zeroed using dd command.
	AerospikeVolumeMethodDD AerospikeVolumeMethod = "dd"

	// AerospikeVolumeMethodHeaderCleanup specifies the first 8MiB of the block volume header
	// should be zeroed using the dd command.
	// Use this method only if the underlying device does not contain old Aerospike data.
	AerospikeVolumeMethodHeaderCleanup AerospikeVolumeMethod = "headerCleanup"

	// AerospikeVolumeMethodBlkdiscard specifies that block volume should be discarded using the blkdiscard command.
	AerospikeVolumeMethodBlkdiscard AerospikeVolumeMethod = "blkdiscard"

	// AerospikeVolumeMethodBlkdiscardWithHeaderCleanup specifies that the block volume
	// should be discarded using the blkdiscard command, along with an 8MiB header cleanup.
	// Use this method only if the underlying device does not contain old Aerospike data.
	AerospikeVolumeMethodBlkdiscardWithHeaderCleanup AerospikeVolumeMethod = "blkdiscardWithHeaderCleanup"

	// AerospikeVolumeMethodDeleteFiles specifies the filesystem volume
	// should be initialized by deleting files.
	AerospikeVolumeMethodDeleteFiles AerospikeVolumeMethod = "deleteFiles"

	// AerospikeVolumeSingleCleanupThread specifies the single thread
	// for disks cleanup in init container.
	AerospikeVolumeSingleCleanupThread int = 1
)

// AerospikePersistentVolumePolicySpec contains policies to manage persistent volumes.
type AerospikePersistentVolumePolicySpec struct {

	// InitMethod determines how volumes attached to Aerospike server pods are initialized when the pods come up the
	// first time. Defaults to "none".
	// +kubebuilder:validation:Enum=none;dd;headerCleanup;blkdiscard;blkdiscardWithHeaderCleanup;deleteFiles
	// +optional
	InputInitMethod *AerospikeVolumeMethod `json:"initMethod,omitempty"`

	// WipeMethod determines how volumes attached to Aerospike server pods are wiped for dealing with storage format
	// changes.
	// +kubebuilder:validation:Enum=dd;blkdiscard;deleteFiles
	// +optional
	InputWipeMethod *AerospikeVolumeMethod `json:"wipeMethod,omitempty"`

	// CascadeDelete determines if the persistent volumes are deleted after the pod this volume binds to is
	// terminated and removed from the cluster.
	// +optional
	InputCascadeDelete *bool `json:"cascadeDelete,omitempty"`

	// Effective/operative value to use as the volume init method after applying defaults.
	// +kubebuilder:validation:Enum=none;dd;headerCleanup;blkdiscard;blkdiscardWithHeaderCleanup;deleteFiles
	// +optional
	InitMethod AerospikeVolumeMethod `json:"effectiveInitMethod,omitempty"`

	// Effective/operative value to use as the volume wipe method after applying defaults.
	// +optional
	// +kubebuilder:validation:Enum=dd;blkdiscard;deleteFiles
	WipeMethod AerospikeVolumeMethod `json:"effectiveWipeMethod,omitempty"`

	// Effective/operative value to use for cascade delete after applying defaults.
	// +optional
	CascadeDelete bool `json:"effectiveCascadeDelete,omitempty"`
}

// AerospikeServerVolumeAttachment is a volume attachment in the Aerospike server container.
type AerospikeServerVolumeAttachment struct {
	// Path to attach the volume on the Aerospike server container.
	Path string `json:"path"`

	// AttachmentOptions that control how the volume is attached.
	AttachmentOptions `json:",inline"`
}

// VolumeAttachment specifies volume attachment to a container.
type VolumeAttachment struct {
	// ContainerName is the name of the container to attach this volume to.
	ContainerName string `json:"containerName"`

	// Path to attach the volume on the container.
	Path string `json:"path"`

	// AttachmentOptions that control how the volume is attached.
	AttachmentOptions `json:",inline"`
}

// AttachmentOptions that control how a volume is mounted or attached.
type AttachmentOptions struct {
	// +optional
	MountOptions `json:"mountOptions,omitempty"`
}

type MountOptions struct {
	// Mounted read-only if true, read-write otherwise (false or unspecified).
	// Defaults to false.
	// +optional
	ReadOnly *bool `json:"readOnly,omitempty"`

	// Path within the volume from which the container's volume should be mounted.
	// Defaults to "" (volume's root).
	// +optional
	SubPath string `json:"subPath,omitempty"`

	// mountPropagation determines how mounts are propagated from the host
	// to container and the other way around.
	// When not set, MountPropagationNone is used.
	// This field is beta in 1.10.
	// +optional
	MountPropagation *corev1.MountPropagationMode `json:"mountPropagation,omitempty"`

	// Expanded path within the volume from which the container's volume should be mounted.
	// Behaves similarly to SubPath but environment variable references $(
	// VAR_NAME) are expanded using the container's environment.
	// Defaults to "" (volume's root).
	// SubPathExpr and SubPath are mutually exclusive.
	// +optional
	SubPathExpr string `json:"subPathExpr,omitempty"`
}

// PersistentVolumeSpec describes a persistent volume to claim and attach to Aerospike pods.
// +k8s:openapi-gen=true
type PersistentVolumeSpec struct { //nolint:govet // for readability
	AerospikeObjectMeta `json:"metadata,omitempty"`

	// StorageClass should be pre-created by user.
	StorageClass string `json:"storageClass"`

	// VolumeMode specifies if the volume is block/raw or a filesystem.
	// +kubebuilder:validation:Enum=Block;Filesystem
	VolumeMode corev1.PersistentVolumeMode `json:"volumeMode"`

	// Size of volume.
	Size resource.Quantity `json:"size"`

	// AccessModes contains the desired access modes the volume should have.
	// More info: https://kubernetes.io/docs/concepts/storage/persistent-volumes/#access-modes
	// +kubebuilder:validation:items:Enum=ReadOnlyMany;ReadWriteMany;ReadWriteOnce;ReadWriteOncePod
	// +optional
	AccessModes []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty" protobuf:"bytes,1,rep,name=accessModes,casttype=PersistentVolumeAccessMode"` //nolint:lll // for readability

	// A label query over volumes to consider for binding.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// VolumeSource is the source of a volume to mount.
// Only one of its members may be specified.
type VolumeSource struct {
	// EmptyDir represents a temporary directory that shares a pod's lifetime.
	// More info: https://kubernetes.io/docs/concepts/storage/volumes#emptydir
	// +optional
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty" protobuf:"bytes,2,opt,name=emptyDir"`

	// +optional
	Secret *corev1.SecretVolumeSource `json:"secret,omitempty" protobuf:"bytes,6,opt,name=secret"`

	// ConfigMap represents a configMap that should populate this volume
	// +optional
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty" protobuf:"bytes,19,opt,name=configMap"`

	// +optional
	PersistentVolume *PersistentVolumeSpec `json:"persistentVolume,omitempty"`

	// HostPath represents a directory on the host provisioned by an administrator.
	// This is useful for exposing host paths to pods in a controlled, read-only manner.
	// More info: https://kubernetes.io/docs/concepts/storage/volumes#hostpath
	// +optional
	HostPath *corev1.HostPathVolumeSource `json:"hostPath,omitempty"`
}

type VolumeSpec struct {
	// TODO: should this be inside source.PV or other type of source will also need this
	// Contains policies for this volume.
	AerospikePersistentVolumePolicySpec `json:",inline"`

	// Name for this volume, Name or path should be given.
	Name string `json:"name"`

	// Source of this volume.
	// +optional
	Source VolumeSource `json:"source,omitempty"`

	// Aerospike attachment of this volume on Aerospike server container.
	// +optional
	Aerospike *AerospikeServerVolumeAttachment `json:"aerospike,omitempty"`

	// Sidecars are side containers where this volume will be mounted
	// +optional
	Sidecars []VolumeAttachment `json:"sidecars,omitempty"`

	// InitContainers are additional init containers where this volume will be mounted
	// +optional
	InitContainers []VolumeAttachment `json:"initContainers,omitempty"`
}

// AerospikeStorageSpec lists persistent volumes to claim and attach to Aerospike pods and persistence policies.
// +k8s:openapi-gen=true
type AerospikeStorageSpec struct { //nolint:govet // for readability
	// FileSystemVolumePolicy contains default policies for filesystem volumes.
	// +optional
	FileSystemVolumePolicy AerospikePersistentVolumePolicySpec `json:"filesystemVolumePolicy,omitempty"`

	// BlockVolumePolicy contains default policies for block volumes.
	// +optional
	BlockVolumePolicy AerospikePersistentVolumePolicySpec `json:"blockVolumePolicy,omitempty"`

	// CleanupThreads contains the maximum number of cleanup threads(dd or blkdiscard) per init container.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	// +optional
	CleanupThreads int `json:"cleanupThreads,omitempty"`

	// LocalStorageClasses contains a list of storage classes which provisions local volumes.
	// +optional
	LocalStorageClasses []string `json:"localStorageClasses,omitempty"`

	// DeleteLocalStorageOnRestart enables the deletion of local storage PVCs when a pod is restarted or rescheduled
	// by AKO as part of a planned operation (rolling restart, image upgrade).
	// It only considers local storage classes given in the localStorageClasses field.
	// +optional
	DeleteLocalStorageOnRestart *bool `json:"deleteLocalStorageOnRestart,omitempty"`

	// DeleteLocalStorageOnPodRecovery enables the deletion of local storage PVCs when AKO recovers a failed pod.
	// Defaults to false.
	// WARNING: enabling this will cause permanent data loss for local volumes on the failed pod.
	// Only enable this when the data on the local disk is known to be corrupted or unrecoverable.
	// Requires localStorageClasses to be non-empty.
	// +optional
	DeleteLocalStorageOnPodRecovery *bool `json:"deleteLocalStorageOnPodRecovery,omitempty"`

	// Volumes list to attach to created pods.
	// +patchMergeKey=name
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=name
	// +optional
	Volumes []VolumeSpec `json:"volumes,omitempty" patchStrategy:"merge" patchMergeKey:"name"`
}

// AerospikeClusterStatusSpec captures the current status of the cluster.
type AerospikeClusterStatusSpec struct { //nolint:govet // for readability
	// Aerospike cluster size
	// +optional
	Size int32 `json:"size,omitempty"`

	// Aerospike server image
	// +optional
	Image string `json:"image,omitempty"`

	// MaxUnavailable is the percentage/number of pods that can be allowed to go down or unavailable before application
	// disruption. This value is used to create PodDisruptionBudget. Defaults to 1.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// Disable the PodDisruptionBudget creation for the Aerospike cluster.
	// +optional
	DisablePDB *bool `json:"disablePDB,omitempty"`

	// If set true then multiple pods can be created per Kubernetes Node.
	// This will create a NodePort service for each Pod.
	// NodePort, as the name implies, opens a specific port on all the Kubernetes Nodes ,
	// and any traffic that is sent to this port is forwarded to the service.
	// Here service picks a random port in range (30000-32767), so these port should be open.
	//
	// If set false then only single pod can be created per Kubernetes Node.
	// This will create Pods using hostPort setting.
	// The container port will be exposed to the external network at <hostIP>:<hostPort>,
	// where the hostIP is the IP address of the Kubernetes Node where the container is running and
	// the hostPort is the port requested by the user.
	//
	// Deprecated: MultiPodPerHost is now part of podSpec
	// +optional
	MultiPodPerHost *bool `json:"multiPodPerHost,omitempty"`

	// Storage specify persistent storage to use for the Aerospike pods.
	// +optional
	Storage AerospikeStorageSpec `json:"storage,omitempty"`

	// AerospikeAccessControl has the Aerospike roles and users definitions.
	// Required if aerospike cluster security is enabled.
	// +optional
	AerospikeAccessControl *AerospikeAccessControlSpec `json:"aerospikeAccessControl,omitempty"`

	// AerospikeConfig sets config in aerospike.conf file. Other configs are taken as default
	// +kubebuilder:pruning:PreserveUnknownFields
	// +nullable
	// +optional
	AerospikeConfig *AerospikeConfigSpec `json:"aerospikeConfig,omitempty"`

	// EnableDynamicConfigUpdate enables dynamic config update flow of the operator.
	// If enabled, operator will try to update the Aerospike config dynamically.
	// In case of inconsistent state during dynamic config update, operator falls back to rolling restart.
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Enable Dynamic Config Update"
	// +optional
	EnableDynamicConfigUpdate *bool `json:"enableDynamicConfigUpdate,omitempty"`

	// EnableRackIDOverride enables dynamic allocation of rack IDs to pods after they get scheduled.
	// When enabled, the operator will watch for changes to the aerospike.com/override-rack-id annotation on pods
	// and reconcile when this annotation value changes. This allows rack IDs to be dynamically assigned to pods
	// based on their scheduling location or other external factors.
	// AKO does not manage node distribution across racks, which may result in uneven rack placement. Use with caution.
	// This feature requires a single rack configuration (multiple racks are not allowed when enabled).
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Enable Rack ID Override"
	// +optional
	EnableRackIDOverride *bool `json:"enableRackIDOverride,omitempty"`

	// IgnoreSidecarFailure controls whether cluster operations are blocked when a
	// sidecar container is failing but the Aerospike server container is still running.
	// +optional
	IgnoreSidecarFailure *bool `json:"ignoreSidecarFailure,omitempty"`

	// IsReadinessProbeEnabled tells whether the readiness probe is present in all pods or not.
	// Moreover, PodDisruptionBudget should be created for the Aerospike cluster only when this field is enabled.
	// +optional
	IsReadinessProbeEnabled bool `json:"isReadinessProbeEnabled"`

	// Define resources requests and limits for Aerospike Server Container.
	// Please contact aerospike for proper sizing exercise
	// Only Memory and Cpu resources can be given
	//
	// Deprecated: Resources field is now part of containerSpec
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// ValidationPolicy controls validation of the Aerospike cluster resource.
	// +optional
	ValidationPolicy *ValidationPolicySpec `json:"validationPolicy,omitempty"`

	// RackConfig Configures the operator to deploy rack aware Aerospike cluster.
	// Pods will be deployed in given racks based on given configuration
	// +nullable
	// +optional
	RackConfig RackConfig `json:"rackConfig,omitempty"`

	// AerospikeNetworkPolicy specifies how clients and tools access the Aerospike cluster.
	// +optional
	AerospikeNetworkPolicy AerospikeNetworkPolicy `json:"aerospikeNetworkPolicy,omitempty"`

	// Certificates to connect to Aerospike. If omitted then certs are taken from the secret 'aerospike-secret'.
	// +optional
	OperatorClientCertSpec *AerospikeOperatorClientCertSpec `json:"operatorClientCertSpec,omitempty"`

	// Additional configuration for create Aerospike pods.
	// +optional
	PodSpec AerospikePodSpec `json:"podSpec,omitempty"`

	// SeedsFinderServices describes services which are used for seeding Aerospike nodes.
	// +optional
	SeedsFinderServices SeedsFinderServices `json:"seedsFinderServices,omitempty"`

	// HeadlessService defines additional configuration parameters for the headless service created to discover
	// Aerospike Cluster nodes
	// +optional
	HeadlessService ServiceSpec `json:"headlessService,omitempty"`

	// PodService defines additional configuration parameters for the pod service created to expose the
	// Aerospike Cluster nodes outside the Kubernetes cluster. This service is only created when
	// `aerospikeNetworkPolicy` is 'networkLoadBalancer' or
	// `multiPodPerHost` is set to `true` and `aerospikeNetworkPolicy` has one of the network types:
	// 'hostInternal', 'hostExternal', 'configuredIP'
	// +optional
	PodService ServiceSpec `json:"podService,omitempty"`

	// RosterNodeBlockList is a list of blocked nodeIDs from roster in a strong-consistency setup
	// +optional
	RosterNodeBlockList []string `json:"rosterNodeBlockList,omitempty"`

	// K8sNodeBlockList is a list of Kubernetes nodes which are not used for Aerospike pods.
	// +optional
	K8sNodeBlockList []string `json:"k8sNodeBlockList,omitempty"`

	// Operations is a list of on-demand operation to be performed on the Aerospike cluster.
	// +optional
	Operations []OperationSpec `json:"operations,omitempty"`

	// RestartStrategy configures transient operator behaviour applied around a rolling pod restart
	// or upgrade.
	// +optional
	RestartStrategy *RestartStrategy `json:"restartStrategy,omitempty"`

	// PreviewFeatures is a list of Aerospike server preview feature names to enable via the
	// --preview startup flag. Config gated behind a preview feature makes the server fail at
	// startup if the flag is not present. A feature that has graduated to GA must not be listed:
	// "index-checkpoint" is a preview feature in server 8.2.0 only, and is GA from 8.2.1.
	// +optional
	PreviewFeatures []string `json:"previewFeatures,omitempty"`
}

// AerospikeClusterStatus defines the observed state of AerospikeCluster
// +k8s:openapi-gen=true
type AerospikeClusterStatus struct { //nolint:govet // for readability
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Add custom validation
	// using kubebuilder tags: https://book-v1.book.kubebuilder.io/beyond_basics/generating_crd.html
	// +nullable
	// The current state of Aerospike cluster.
	AerospikeClusterStatusSpec `json:",inline"`

	// Conditions is a list of conditions representing the current state of the AerospikeCluster.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// Pods has Aerospike specific status of the pods.
	// This is map instead of the conventional map as list convention to allow each pod to patch update its own
	// status. The map key is the name of the pod.
	// +patchStrategy=strategic
	// +optional
	Pods map[string]AerospikePodStatus `json:"pods" patchStrategy:"strategic"`

	// Phase denotes the current phase of Aerospike cluster operation.
	// +optional
	Phase AerospikeClusterPhase `json:"phase,omitempty"`

	// Selector specifies the label selector for the Aerospike pods.
	// +optional
	Selector string `json:"selector,omitempty"`

	// DynamicMigrateFillDelay is the migrate-fill-delay value most recently applied dynamically
	// by AKO on the cluster. This reflects the live value on the server, which may differ from
	// aerospikeConfig.service.migrate-fill-delay during rolling restarts, upgrades, or scale-down.
	// Defaults to the aerospikeConfig.service.migrate-fill-delay value on cluster creation.
	// +optional
	DynamicMigrateFillDelay uint32 `json:"dynamicMigrateFillDelay,omitempty"`
}

// AerospikeNetworkType specifies the type of network address to use.
// +k8s:openapi-gen=true
type AerospikeNetworkType string

const (
	// AerospikeNetworkTypeUnspecified implies using default access.
	AerospikeNetworkTypeUnspecified AerospikeNetworkType = ""

	// AerospikeNetworkTypePod specifies access using the PodIP and actual Aerospike service port.
	AerospikeNetworkTypePod AerospikeNetworkType = "pod"

	// AerospikeNetworkTypeHostInternal specifies access using the Kubernetes host's internal IP.
	// If the cluster runs single pod per Kubernetes host,
	// the access port will the actual aerospike port else it will be a mapped port.
	AerospikeNetworkTypeHostInternal AerospikeNetworkType = "hostInternal"

	// AerospikeNetworkTypeHostExternal specifies access using the Kubernetes host's external IP.
	// If the cluster runs single pod per Kubernetes host,
	// the access port will the actual aerospike port else it will be a mapped port.
	AerospikeNetworkTypeHostExternal AerospikeNetworkType = "hostExternal"

	// AerospikeNetworkTypeConfigured specifies access/alternateAccess using the user configuredIP.
	// label "aerospike.com/configured-access-address" in k8s node will be used as `accessAddress`
	// label "aerospike.com/configured-alternate-access-address" in k8s node will be used as `alternateAccessAddress`
	AerospikeNetworkTypeConfigured AerospikeNetworkType = "configuredIP"

	// AerospikeNetworkTypeCustomInterface specifies any other custom interface to be used with Aerospike
	AerospikeNetworkTypeCustomInterface AerospikeNetworkType = "customInterface"

	// AerospikeNetworkTypeNetworkLoadBalancer specifies access using one cluster-level
	// network load balancer address.
	// It is only applicable for alternateAccess and tlsAlternateAccess.
	// When set alternateAccess advertises loadBalancerAlternateAccessAddress and
	// tlsAlternateAccess advertises loadBalancerTLSAlternateAccessAddress.
	// The per-pod NodePort distinguishes nodes.
	// AKO creates the pod service even when multiPodPerHost is false.
	AerospikeNetworkTypeNetworkLoadBalancer AerospikeNetworkType = "networkLoadBalancer"
)

// AerospikeNetworkPolicy specifies how clients and tools access the Aerospike cluster.
type AerospikeNetworkPolicy struct {
	// AccessType is the type of network address to use for Aerospike access address.
	// Defaults to hostInternal.
	// +kubebuilder:validation:Enum=pod;hostInternal;hostExternal;configuredIP;customInterface
	// +kubebuilder:default="hostInternal"
	// +optional
	AccessType AerospikeNetworkType `json:"access,omitempty"`

	// CustomAccessNetworkNames is the list of the pod's network interfaces used for Aerospike access address.
	// Each element in the list is specified with a namespace and the name of a NetworkAttachmentDefinition,
	// separated by a forward slash (/).
	// These elements must be defined in the pod annotation k8s.v1.cni.cncf.io/networks in order to assign
	// network interfaces to the pod.
	// Required with 'customInterface' access type.
	// +kubebuilder:validation:MinItems:=1
	// +optional
	CustomAccessNetworkNames []string `json:"customAccessNetworkNames,omitempty"`

	// AlternateAccessType is the type of network address to use for Aerospike alternate access address.
	// Defaults to hostExternal.
	// +kubebuilder:validation:Enum=pod;hostInternal;hostExternal;configuredIP;customInterface;networkLoadBalancer
	// +kubebuilder:default="hostExternal"
	// +optional
	AlternateAccessType AerospikeNetworkType `json:"alternateAccess,omitempty"`

	// CustomAlternateAccessNetworkNames is the list of the pod's network interfaces used for Aerospike
	// alternate access address.
	// Each element in the list is specified with a namespace and the name of a NetworkAttachmentDefinition,
	// separated by a forward slash (/).
	// These elements must be defined in the pod annotation k8s.v1.cni.cncf.io/networks in order to assign
	// network interfaces to the pod.
	// Required with 'customInterface' alternateAccess type
	// +kubebuilder:validation:MinItems:=1
	// +optional
	CustomAlternateAccessNetworkNames []string `json:"customAlternateAccessNetworkNames,omitempty"`

	// TLSAccessType is the type of network address to use for Aerospike TLS access address.
	// Defaults to hostInternal.
	// +kubebuilder:validation:Enum=pod;hostInternal;hostExternal;configuredIP;customInterface
	// +kubebuilder:default="hostInternal"
	// +optional
	TLSAccessType AerospikeNetworkType `json:"tlsAccess,omitempty"`

	// CustomTLSAccessNetworkNames is the list of the pod's network interfaces used for Aerospike TLS access address.
	// Each element in the list is specified with a namespace and the name of a NetworkAttachmentDefinition,
	// separated by a forward slash (/).
	// These elements must be defined in the pod annotation k8s.v1.cni.cncf.io/networks in order to assign
	// network interfaces to the pod.
	// Required with 'customInterface' tlsAccess type
	// +kubebuilder:validation:MinItems:=1
	// +optional
	CustomTLSAccessNetworkNames []string `json:"customTLSAccessNetworkNames,omitempty"`

	// TLSAlternateAccessType is the type of network address to use for Aerospike TLS alternate access address.
	// Defaults to hostExternal.
	// +kubebuilder:validation:Enum=pod;hostInternal;hostExternal;configuredIP;customInterface;networkLoadBalancer
	// +kubebuilder:default="hostExternal"
	// +optional
	TLSAlternateAccessType AerospikeNetworkType `json:"tlsAlternateAccess,omitempty"`

	// CustomTLSAlternateAccessNetworkNames is the list of the pod's network interfaces used for Aerospike TLS
	// alternate access address.
	// Each element in the list is specified with a namespace and the name of a NetworkAttachmentDefinition,
	// separated by a forward slash (/).
	// These elements must be defined in the pod annotation k8s.v1.cni.cncf.io/networks in order to assign
	// network interfaces to the pod.
	// Required with 'customInterface' tlsAlternateAccess type
	// +kubebuilder:validation:MinItems:=1
	// +optional
	CustomTLSAlternateAccessNetworkNames []string `json:"customTLSAlternateAccessNetworkNames,omitempty"`

	// LoadBalancerAlternateAccessAddress is the IPv4 address, IPv6 address, or FQDN of the
	// cluster-level network load balancer or PSC endpoint advertised for alternate access.
	// An IPv6 address needs advertise-ipv6 set in aerospikeConfig.service.
	// Required when alternateAccess is 'networkLoadBalancer'.
	// +optional
	LoadBalancerAlternateAccessAddress string `json:"loadBalancerAlternateAccessAddress,omitempty"`

	// LoadBalancerTLSAlternateAccessAddress is the IPv4 address, IPv6 address, or FQDN of the
	// cluster-level network load balancer or PSC endpoint advertised for TLS alternate access.
	// An IPv6 address needs advertise-ipv6 set in aerospikeConfig.service.
	// Required when tlsAlternateAccess is 'networkLoadBalancer'.
	// +optional
	LoadBalancerTLSAlternateAccessAddress string `json:"loadBalancerTLSAlternateAccessAddress,omitempty"`

	// FabricType is the type of network address to use for Aerospike fabric address.
	// Defaults is empty meaning all interfaces 'any'.
	// +kubebuilder:validation:Enum:=customInterface
	// +optional
	FabricType AerospikeNetworkType `json:"fabric,omitempty"`

	// CustomFabricNetworkNames is the list of the pod's network interfaces used for Aerospike fabric address.
	// Each element in the list is specified with a namespace and the name of a NetworkAttachmentDefinition,
	// separated by a forward slash (/).
	// These elements must be defined in the pod annotation k8s.v1.cni.cncf.io/networks in order to assign
	// network interfaces to the pod.
	// Required with 'customInterface' fabric type
	// +kubebuilder:validation:MinItems:=1
	// +optional
	CustomFabricNetworkNames []string `json:"customFabricNetworkNames,omitempty"`

	// TLSFabricType is the type of network address to use for Aerospike TLS fabric address.
	// Defaults is empty meaning all interfaces 'any'.
	// +kubebuilder:validation:Enum:=customInterface
	// +optional
	TLSFabricType AerospikeNetworkType `json:"tlsFabric,omitempty"`

	// CustomTLSFabricNetworkNames is the list of the pod's network interfaces used for Aerospike TLS fabric address.
	// Each element in the list is specified with a namespace and the name of a NetworkAttachmentDefinition,
	// separated by a forward slash (/).
	// These elements must be defined in the pod annotation k8s.v1.cni.cncf.io/networks in order to assign network
	// interfaces to the pod.
	// Required with 'customInterface' tlsFabric type
	// +kubebuilder:validation:MinItems:=1
	// +optional
	CustomTLSFabricNetworkNames []string `json:"customTLSFabricNetworkNames,omitempty"`
}

// AerospikeInstanceSummary defines the observed state of a pod's Aerospike Server Instance.
// +k8s:openapi-gen=true
type AerospikeInstanceSummary struct { //nolint:govet // for readability
	// ClusterName is the name of the Aerospike cluster this pod belongs to.
	ClusterName string `json:"clusterName"`

	// NodeID is the unique Aerospike ID for this pod.
	NodeID string `json:"nodeID"`

	// RackID of rack to which this node belongs
	// +optional
	RackID int `json:"rackID,omitempty"`

	// TLSName is the TLS name of this pod in the Aerospike cluster.
	// +optional
	TLSName string `json:"tlsName,omitempty"`

	// AccessEndpoints are the access endpoints for this pod.
	// +optional
	AccessEndpoints []string `json:"accessEndpoints,omitempty"`

	// AlternateAccessEndpoints are the alternate access endpoints for this pod.
	// +optional
	AlternateAccessEndpoints []string `json:"alternateAccessEndpoints,omitempty"`

	// TLSAccessEndpoints are the TLS access endpoints for this pod.
	// +optional
	TLSAccessEndpoints []string `json:"tlsAccessEndpoints,omitempty"`

	// TLSAlternateAccessEndpoints are the alternate TLS access endpoints for this pod.
	// +optional
	TLSAlternateAccessEndpoints []string `json:"tlsAlternateAccessEndpoints,omitempty"`
}

// AerospikePodStatus contains the Aerospike specific status of the Aerospike
// server pods.
// +k8s:openapi-gen=true
type AerospikePodStatus struct { //nolint:govet // for readability
	// Image is the Aerospike image this pod is running.
	Image string `json:"image"`

	// InitImage is the Aerospike init image this pod's init container is running.
	// +optional
	InitImage string `json:"initImage,omitempty"`

	// PodIP is the pod's primary IP in the K8s network.
	PodIP string `json:"podIP"`

	// HostInternalIP is the primary internal IP of the K8s host this pod is scheduled on.
	// +optional
	HostInternalIP string `json:"hostInternalIP,omitempty"`

	// HostExternalIP is the primary external IP of the K8s host this pod is scheduled on.
	// +optional
	HostExternalIP string `json:"hostExternalIP,omitempty"`

	// PodPort is the port K8s internal Aerospike clients can connect to.
	PodPort int `json:"podPort"`

	// ServicePort is the port Aerospike clients outside K8s can connect to.
	// +optional
	ServicePort int32 `json:"servicePort,omitempty"`

	// PodAdminPort is the admin port K8s internal Aerospike clients can connect to.
	// Admin port is a reserved port for administrative tools,
	// ensuring cluster accessibility even during application overload scenarios.
	// +optional
	PodAdminPort int32 `json:"podAdminPort,omitempty"`

	// ServiceAdminPort is the admin port Aerospike clients outside K8s can connect to.
	// Admin port is a reserved port for administrative tools,
	// ensuring cluster accessibility even during application overload scenarios.
	// +optional
	ServiceAdminPort int32 `json:"serviceAdminPort,omitempty"`

	// Aerospike server instance summary for this pod.
	// +optional
	Aerospike AerospikeInstanceSummary `json:"aerospike,omitempty"`

	// InitializedVolumes is the list of volume names that have already been
	// initialized.
	// +optional
	InitializedVolumes []string `json:"initializedVolumes,omitempty"`

	// DirtyVolumes is the list of volume names that are removed
	// from aerospike namespaces and will be cleaned during init
	// if they are reused in any namespace.
	// +optional
	DirtyVolumes []string `json:"dirtyVolumes,omitempty"`

	// AerospikeConfigHash is ripemd160 hash of aerospikeConfig used by this pod
	AerospikeConfigHash string `json:"aerospikeConfigHash"`

	// NetworkPolicyHash is ripemd160 hash of NetworkPolicy used by this pod
	NetworkPolicyHash string `json:"networkPolicyHash"`

	// PodSpecHash is ripemd160 hash of PodSpec used by this pod
	PodSpecHash string `json:"podSpecHash"`

	// DynamicConfigUpdateStatus is the status of dynamic config update operation.
	// Empty "" status means successful update.
	// +optional
	DynamicConfigUpdateStatus DynamicConfigUpdateStatus `json:"dynamicConfigUpdateStatus,omitempty"`

	// RackIDOverridden indicates whether this pod is picking rackID dynamically based on
	// the override-rack-id annotation. When true, the pod's rackID is determined
	// from the pod annotation rather than the static rack configuration.
	// +optional
	RackIDOverridden bool `json:"rackIDOverridden,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Size",type=string,JSONPath=`.spec.size`
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.image`
// +kubebuilder:printcolumn:name="MultiPodPerHost",type=boolean,JSONPath=`.spec.podSpec.multiPodPerHost`
// +kubebuilder:printcolumn:name="HostNetwork",type=boolean,JSONPath=`.spec.podSpec.hostNetwork`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Paused",type="string",JSONPath=".status.conditions[?(@.type=='Paused')].status"
// +kubebuilder:subresource:scale:specpath=.spec.size,statuspath=.status.size,selectorpath=.status.selector

// AerospikeCluster is the schema for the AerospikeCluster API
// +operator-sdk:csv:customresourcedefinitions:displayName="Aerospike Cluster",resources={{Service, v1},{Pod,v1},{StatefulSet,v1}}
// +kubebuilder:metadata:annotations="aerospike-kubernetes-operator/version=4.8.0-dev1"
//
//nolint:lll // for readability
type AerospikeCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AerospikeClusterSpec   `json:"spec,omitempty"`
	Status AerospikeClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AerospikeClusterList contains a list of AerospikeCluster
type AerospikeClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AerospikeCluster `json:"items"`
}

// CopySpecToStatus copy spec in status. Spec to Status DeepCopy doesn't work. It fails in reflect lib.
func CopySpecToStatus(spec *AerospikeClusterSpec) (*AerospikeClusterStatusSpec, error) {
	status := AerospikeClusterStatusSpec{}

	status.Size = spec.Size
	status.Image = spec.Image
	status.MaxUnavailable = spec.MaxUnavailable

	// Storage
	statusStorage := lib.DeepCopy(&spec.Storage).(*AerospikeStorageSpec)

	status.Storage = *statusStorage

	if spec.AerospikeAccessControl != nil {
		// AerospikeAccessControl
		statusAerospikeAccessControl := lib.DeepCopy(
			spec.AerospikeAccessControl,
		).(*AerospikeAccessControlSpec)

		status.AerospikeAccessControl = statusAerospikeAccessControl
	}

	if spec.AerospikeConfig != nil {
		// AerospikeConfig
		statusAerospikeConfig := lib.DeepCopy(
			spec.AerospikeConfig,
		).(*AerospikeConfigSpec)

		status.AerospikeConfig = statusAerospikeConfig
	}

	if spec.ValidationPolicy != nil {
		// ValidationPolicy
		statusValidationPolicy := lib.DeepCopy(
			spec.ValidationPolicy,
		).(*ValidationPolicySpec)

		status.ValidationPolicy = statusValidationPolicy
	}

	// RackConfig
	statusRackConfig := lib.DeepCopy(&spec.RackConfig).(*RackConfig)
	status.RackConfig = *statusRackConfig

	// AerospikeNetworkPolicy
	statusAerospikeNetworkPolicy := lib.DeepCopy(
		&spec.AerospikeNetworkPolicy,
	).(*AerospikeNetworkPolicy)

	status.AerospikeNetworkPolicy = *statusAerospikeNetworkPolicy

	if spec.OperatorClientCertSpec != nil {
		clientCertSpec := lib.DeepCopy(
			spec.OperatorClientCertSpec,
		).(*AerospikeOperatorClientCertSpec)

		status.OperatorClientCertSpec = clientCertSpec
	}

	if spec.EnableDynamicConfigUpdate != nil {
		enableDynamicConfigUpdate := *spec.EnableDynamicConfigUpdate
		status.EnableDynamicConfigUpdate = &enableDynamicConfigUpdate
	}

	if spec.EnableRackIDOverride != nil {
		enableRackIDOverride := *spec.EnableRackIDOverride
		status.EnableRackIDOverride = &enableRackIDOverride
	}

	if spec.DisablePDB != nil {
		disablePDB := *spec.DisablePDB
		status.DisablePDB = &disablePDB
	}

	if spec.IgnoreSidecarFailure != nil {
		ignoreSidecarFailure := *spec.IgnoreSidecarFailure
		status.IgnoreSidecarFailure = &ignoreSidecarFailure
	}

	// Storage
	statusPodSpec := lib.DeepCopy(&spec.PodSpec).(*AerospikePodSpec)
	status.PodSpec = *statusPodSpec

	// Services
	seedsFinderServices := lib.DeepCopy(
		&spec.SeedsFinderServices,
	).(*SeedsFinderServices)

	status.SeedsFinderServices = *seedsFinderServices

	headlessService := lib.DeepCopy(
		&spec.HeadlessService,
	).(*ServiceSpec)

	status.HeadlessService = *headlessService

	podService := lib.DeepCopy(
		&spec.PodService,
	).(*ServiceSpec)

	status.PodService = *podService

	// RosterNodeBlockList
	if len(spec.RosterNodeBlockList) != 0 {
		rosterNodeBlockList := lib.DeepCopy(
			&spec.RosterNodeBlockList,
		).(*[]string)

		status.RosterNodeBlockList = *rosterNodeBlockList
	}

	if len(spec.K8sNodeBlockList) != 0 {
		k8sNodeBlockList := lib.DeepCopy(&spec.K8sNodeBlockList).(*[]string)

		status.K8sNodeBlockList = *k8sNodeBlockList
	}

	if len(spec.Operations) != 0 {
		operations := lib.DeepCopy(&spec.Operations).(*[]OperationSpec)

		status.Operations = *operations
	}

	if spec.RestartStrategy != nil {
		status.RestartStrategy = spec.RestartStrategy.DeepCopy()
	}

	if len(spec.PreviewFeatures) != 0 {
		previewFeatures := lib.DeepCopy(&spec.PreviewFeatures).(*[]string)

		status.PreviewFeatures = *previewFeatures
	}

	return &status, nil
}

// CopyStatusToSpec copy status in spec. Status to Spec DeepCopy doesn't work. It fails in reflect lib.
func CopyStatusToSpec(status *AerospikeClusterStatusSpec) (*AerospikeClusterSpec, error) {
	spec := AerospikeClusterSpec{}

	spec.Size = status.Size
	spec.Image = status.Image
	spec.MaxUnavailable = status.MaxUnavailable

	// Storage
	specStorage := lib.DeepCopy(&status.Storage).(*AerospikeStorageSpec)
	spec.Storage = *specStorage

	if status.AerospikeAccessControl != nil {
		// AerospikeAccessControl
		specAerospikeAccessControl := lib.DeepCopy(
			status.AerospikeAccessControl,
		).(*AerospikeAccessControlSpec)

		spec.AerospikeAccessControl = specAerospikeAccessControl
	}

	// AerospikeConfig
	if status.AerospikeConfig != nil {
		specAerospikeConfig := lib.DeepCopy(
			status.AerospikeConfig,
		).(*AerospikeConfigSpec)

		spec.AerospikeConfig = specAerospikeConfig
	}

	if status.ValidationPolicy != nil {
		// ValidationPolicy
		specValidationPolicy := lib.DeepCopy(
			status.ValidationPolicy,
		).(*ValidationPolicySpec)

		spec.ValidationPolicy = specValidationPolicy
	}

	// RackConfig
	specRackConfig := lib.DeepCopy(&status.RackConfig).(*RackConfig)

	spec.RackConfig = *specRackConfig

	// AerospikeNetworkPolicy
	specAerospikeNetworkPolicy := lib.DeepCopy(
		&status.AerospikeNetworkPolicy,
	).(*AerospikeNetworkPolicy)

	spec.AerospikeNetworkPolicy = *specAerospikeNetworkPolicy

	if status.OperatorClientCertSpec != nil {
		clientCertSpec := lib.DeepCopy(
			status.OperatorClientCertSpec,
		).(*AerospikeOperatorClientCertSpec)

		spec.OperatorClientCertSpec = clientCertSpec
	}

	if status.EnableDynamicConfigUpdate != nil {
		enableDynamicConfigUpdate := *status.EnableDynamicConfigUpdate
		spec.EnableDynamicConfigUpdate = &enableDynamicConfigUpdate
	}

	if status.EnableRackIDOverride != nil {
		enableRackIDOverride := *status.EnableRackIDOverride
		spec.EnableRackIDOverride = &enableRackIDOverride
	}

	if status.DisablePDB != nil {
		disablePDB := *status.DisablePDB
		spec.DisablePDB = &disablePDB
	}

	if status.IgnoreSidecarFailure != nil {
		ignoreSidecarFailure := *status.IgnoreSidecarFailure
		spec.IgnoreSidecarFailure = &ignoreSidecarFailure
	}

	// Storage
	specPodSpec := lib.DeepCopy(&status.PodSpec).(*AerospikePodSpec)

	spec.PodSpec = *specPodSpec

	// Services
	seedsFinderServices := lib.DeepCopy(
		&status.SeedsFinderServices,
	).(*SeedsFinderServices)

	spec.SeedsFinderServices = *seedsFinderServices

	headlessService := lib.DeepCopy(
		&status.HeadlessService,
	).(*ServiceSpec)

	spec.HeadlessService = *headlessService

	podService := lib.DeepCopy(
		&status.PodService,
	).(*ServiceSpec)

	spec.PodService = *podService

	// RosterNodeBlockList
	if len(status.RosterNodeBlockList) != 0 {
		rosterNodeBlockList := lib.DeepCopy(
			&status.RosterNodeBlockList,
		).(*[]string)

		spec.RosterNodeBlockList = *rosterNodeBlockList
	}

	if len(status.K8sNodeBlockList) != 0 {
		k8sNodeBlockList := lib.DeepCopy(&status.K8sNodeBlockList).(*[]string)
		spec.K8sNodeBlockList = *k8sNodeBlockList
	}

	if len(status.PreviewFeatures) != 0 {
		previewFeatures := lib.DeepCopy(&status.PreviewFeatures).(*[]string)
		spec.PreviewFeatures = *previewFeatures
	}

	if len(status.Operations) != 0 {
		operations := lib.DeepCopy(&status.Operations).(*[]OperationSpec)
		spec.Operations = *operations
	}

	if status.RestartStrategy != nil {
		spec.RestartStrategy = status.RestartStrategy.DeepCopy()
	}

	return &spec, nil
}
