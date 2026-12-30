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
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	k8svalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/jsonpatch"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/validation"
	lib "github.com/aerospike/aerospike-management-lib"
	"github.com/aerospike/aerospike-management-lib/asconfig"
)

// +kubebuilder:object:generate=false
type AerospikeClusterCustomValidator struct {
}

//nolint:lll // for readability
// +kubebuilder:webhook:path=/validate-asdb-aerospike-com-v1-aerospikecluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=asdb.aerospike.com,resources=aerospikeclusters,verbs=create;update,versions=v1,name=vaerospikecluster.kb.io,admissionReviewVersions={v1}

var _ admission.Validator[*asdbv1.AerospikeCluster] = &AerospikeClusterCustomValidator{}

// ValidateCreate implements admission.Validator so a webhook will be registered for the type
func (acv *AerospikeClusterCustomValidator) ValidateCreate(_ context.Context, aerospikeCluster *asdbv1.AerospikeCluster,
) (admission.Warnings, error) {
	aslog := logf.Log.WithName(asdbv1.ClusterNamespacedName(aerospikeCluster))

	aslog.Info("Validate create")

	warns, vErr := validate(aslog, aerospikeCluster)
	if vErr != nil {
		return warns, vErr
	}

	// Conservative length bounds are enforced on CREATE only.
	// Note: revision character validity (IsDNS1123Label) is checked in
	// validateRackConfig, which runs on both CREATE and UPDATE, because an
	// invalid character would silently corrupt the StatefulSet name at runtime.
	if err := validateNamingConstraints(aerospikeCluster); err != nil {
		return warns, err
	}

	if err := validateAccessControlCreate(&aerospikeCluster.Spec); err != nil {
		return warns, err
	}

	return warns, nil
}

// For each rack it uses a placeholder revision of length
// max(len(rack.Revision), minRevisionReservation) together with the maximum
// rack ID (MaxRackID) and a fixed K8s label rune budget to bound the longest
// label value the controller may place on a Pod in this cluster.
//
// This gives two guarantees:
//   - Racks with revision ≤ minRevisionReservation chars: any future revision
//     up to minRevisionReservation chars is guaranteed to be safe.
//   - Racks with longer revisions: the specific revision length given at
//     CREATE time is validated. Future changes to a longer revision are caught
//     by the per-rack label rune check in ValidateUpdate.
//
// A single projected rune count also subsumes service name checks:
//   - Headless service = cluster.Name (0-char overhead)
//   - LB service = cluster.Name + "-lb" (3-char overhead)
//     Both are shorter than the label-projection budget used for Pod/STS names.
func validateNamingConstraints(cluster *asdbv1.AerospikeCluster) error {
	// cluster.Name is immutable in Kubernetes — a name that passes here is
	// valid for the entire lifetime of the cluster. It is used directly as
	// the headless-service name (and as the base of the LB service name).
	// Kubernetes validates service names as DNS-1035 labels, which is
	// stricter than DNS-1123: the first character must be a lowercase letter,
	// not a digit.
	if errs := k8svalidation.IsDNS1035Label(cluster.Name); len(errs) > 0 {
		return fmt.Errorf(
			"cluster name %q is not a valid Kubernetes service name (DNS-1035): %s",
			cluster.Name, strings.Join(errs, "; "))
	}

	// Find the longest revision length across all racks, falling back to the
	// baseline reservation if all revisions are shorter (or no racks exist).
	// Checking only the maximum is sufficient: a projection valid with the
	// longest placeholder is trivially valid for any shorter placeholder
	// (same cluster name, smaller suffix).
	aerospikeMaxPlaceholderLen := minRevisionReservation

	for idx := range cluster.Spec.RackConfig.Racks {
		if l := len(cluster.Spec.RackConfig.Racks[idx].Revision); l > aerospikeMaxPlaceholderLen {
			aerospikeMaxPlaceholderLen = l
		}
	}

	// Label runes outside the cluster name and the revision placeholder. For
	// the StatefulSet (and the labels derived from it), the fixed segments are
	// three '-' separators, max-width rack id (MaxRackID), and a K8s label
	// value chunk sized for the controller-revision hash (see constants below).
	aerospikeFixedOverhead := 3 + len(strconv.Itoa(asdbv1.MaxRackID))
	totalRuneCount := len(cluster.Name) + aerospikeFixedOverhead + aerospikeMaxPlaceholderLen +
		k8sControllerRevisionHashLabelValueMaxRunes

	// A length check is sufficient: cluster.Name is already DNS-1035, revision
	// is DNS-1123; rune count is the only remaining failure mode for the bound
	// we use here.
	if totalRuneCount > k8svalidation.DNS1123LabelMaxLength {
		excess := totalRuneCount - k8svalidation.DNS1123LabelMaxLength

		return fmt.Errorf(
			"cluster %q: Pod label value would exceed the %d-character DNS label limit "+
				"(cluster name %q = %d chars, revision placeholder = %d chars, fixed overhead = %d chars, "+
				"total = %d chars); reduce by %d character(s) with a smaller cluster name or rack revision",
			cluster.Name, k8svalidation.DNS1123LabelMaxLength,
			cluster.Name, len(cluster.Name), aerospikeMaxPlaceholderLen,
			aerospikeFixedOverhead+k8sControllerRevisionHashLabelValueMaxRunes, totalRuneCount, excess,
		)
	}

	return nil
}

// validateActualPodNames checks that, for the longest StatefulSet name in the
// current spec, a conservative bound on a related Pod label value (StatefulSet
// name + joiner + upper bound for controller-revision hash) does not exceed a
// single DNS-1123 label. This matches the CREATE-time projection, using real
// rack id and revision from the rack the StatefulSet name comes from; only the
// longest name is needed (others are necessarily shorter or equal).
//
// When no user-defined racks are present the controller manages a single
// default rack internally; there is no user-supplied revision to validate,
// so we skip the check entirely.
func validateActualPodNames(cluster *asdbv1.AerospikeCluster) error {
	racks := cluster.Spec.RackConfig.Racks
	if len(racks) == 0 {
		return nil
	}

	// DistributeItems divides cluster.Spec.Size as evenly as possible across
	// racks — the first (Size % len(racks)) racks get one extra pod.
	// This matches exactly what the controller does in getConfiguredRackStateList.
	topology := asdbv1.DistributeItems(cluster.Spec.Size, utils.Len32(racks))

	var longestSTSName string

	var offendingRack *asdbv1.Rack

	for idx := range racks {
		rackSize := topology[idx]
		if rackSize == 0 {
			// This rack gets zero pods in the current distribution; skip.
			continue
		}

		rack := &racks[idx]

		stsName := utils.GetNamespacedNameForSTSOrConfigMap(
			cluster, utils.GetRackIdentifier(rack.ID, rack.Revision),
		).Name
		if len(stsName) > len(longestSTSName) {
			longestSTSName = stsName
			offendingRack = rack
		}
	}

	// controller-revision-hash label value = |StatefulSet name| + '-' + 10 (max controller-revision hash width).
	// maxSTSNameLengthAllowed = 63 (max allowed) - 1 (hyphen) - 10 (max controller-revision hash width).
	maxSTSNameLengthAllowed := k8svalidation.DNS1123LabelMaxLength - 1 - k8sControllerRevisionHashLabelValueMaxRunes

	if len(longestSTSName) > maxSTSNameLengthAllowed {
		excess := len(longestSTSName) - maxSTSNameLengthAllowed

		return fmt.Errorf(
			"cluster %q: rack ID %d (revision %q) would generate "+
				"pod label value exceeding the %d-character DNS label limit; "+
				"reduce by %d character(s) by using a smaller rack ID or rack revision",
			cluster.Name, offendingRack.ID, offendingRack.Revision,
			k8svalidation.DNS1123LabelMaxLength, excess)
	}

	return nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type
func (acv *AerospikeClusterCustomValidator) ValidateDelete(_ context.Context, aerospikeCluster *asdbv1.AerospikeCluster,
) (admission.Warnings, error) {
	aslog := logf.Log.WithName(asdbv1.ClusterNamespacedName(aerospikeCluster))

	aslog.Info("Validate delete")

	return nil, nil
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type
func (acv *AerospikeClusterCustomValidator) ValidateUpdate(_ context.Context,
	oldObject,
	aerospikeCluster *asdbv1.AerospikeCluster,
) (admission.Warnings, error) {
	aslog := logf.Log.WithName(asdbv1.ClusterNamespacedName(aerospikeCluster))

	aslog.Info("Validate update")

	// The finalizer is removed with an update that keeps the spec; re-validating it against
	// rules added since it was admitted would leave the cluster stuck in deletion.
	if !aerospikeCluster.DeletionTimestamp.IsZero() && reflect.DeepEqual(aerospikeCluster.Spec, oldObject.Spec) {
		return nil, nil
	}

	warns, vErr := validate(aslog, aerospikeCluster)

	warnings := make(admission.Warnings, 0, len(warns))
	warnings = append(warnings, warns...)

	if vErr != nil {
		return warnings, vErr
	}

	if err := validateImageUpdate(&oldObject.Spec, &aerospikeCluster.Spec); err != nil {
		return warnings, err
	}

	if err := validateFederalUpgradeInProgress(&aerospikeCluster.Spec, oldObject.Status.Image); err != nil {
		return warnings, err
	}

	if err := validateVersionChange(oldObject, aerospikeCluster); err != nil {
		return warnings, err
	}

	// MultiPodPerHost cannot be updated
	if asdbv1.GetBool(aerospikeCluster.Spec.PodSpec.MultiPodPerHost) !=
		asdbv1.GetBool(oldObject.Spec.PodSpec.MultiPodPerHost) {
		return warnings, fmt.Errorf("cannot update MultiPodPerHost setting")
	}

	if err := validateNetworkPolicyUpdate(
		&oldObject.Spec.AerospikeNetworkPolicy, &aerospikeCluster.Spec.AerospikeNetworkPolicy,
	); err != nil {
		return warnings, err
	}

	if err := validateOperationUpdate(
		&oldObject.Spec, &aerospikeCluster.Spec, &aerospikeCluster.Status,
	); err != nil {
		return warnings, err
	}

	if err := validateAccessControlUpdate(&oldObject.Spec, &aerospikeCluster.Spec); err != nil {
		return warnings, err
	}

	// Block single-step TLS + PKIOnly update
	if err := validateTLSAndPKIOnlyUpdate(
		&oldObject.Spec, &aerospikeCluster.Spec, &aerospikeCluster.Status,
	); err != nil {
		return warnings, err
	}

	if err := validateEnforceFIPSAndPKIOnlyUpdate(
		&oldObject.Spec, &aerospikeCluster.Spec, &oldObject.Status,
	); err != nil {
		return warnings, err
	}

	// Validate AerospikeConfig update
	if err := validateAerospikeConfigUpdate(
		aslog, aerospikeCluster.Spec.AerospikeConfig, oldObject.Spec.AerospikeConfig,
		aerospikeCluster.Status.AerospikeConfig,
	); err != nil {
		return warnings, err
	}

	// Validate RackConfig update
	if err := validateRackUpdate(aslog, oldObject, aerospikeCluster); err != nil {
		return warnings, err
	}

	// Validate EnableParallelScaleDownAcrossRacks toggle restrictions.
	if err := validateParallelScaleDownToggle(oldObject, aerospikeCluster); err != nil {
		return warnings, err
	}

	// Validate concurrent rack revisions limit
	if err := validateConcurrentRackRevisions(oldObject, aerospikeCluster); err != nil {
		return warnings, err
	}

	if err := validateRackRevisionChange(oldObject, aerospikeCluster); err != nil {
		return warnings, err
	}

	// Validate actual pod names to catch silent DNS label overflows at runtime.
	// This uses real rack IDs, real revisions, and the real max ordinal (Size-1),
	// so it only rejects what would actually fail — not a conservative estimate.
	if err := validateActualPodNames(aerospikeCluster); err != nil {
		return warnings, err
	}

	// Validate replication-factor update restrictions
	// Check both: spec-to-spec changes and status-to-spec changes
	if err := validateReplicationFactorUpdateRestrictions(oldObject, aerospikeCluster); err != nil {
		return warnings, err
	}

	warnings = append(warnings, warnCheckpointChanges(oldObject, aerospikeCluster)...)

	return warnings, nil
}

// warnCheckpointChanges emits a warning for the first config change found that causes the
// operator to skip the checkpoint save on the outgoing pod, leaving the replacement pod with
// no data to restore.
//
// Conditions that skip the save:
//   - index-checkpoint-path changed: every namespace's save is skipped (checkpoint lands at abandoned path).
//   - data-size changed (or storage backing switched): that namespace's save is skipped because the
//     checkpoint is incompatible with the replacement pod's new layout.
func warnCheckpointChanges(oldCluster, newCluster *asdbv1.AerospikeCluster) admission.Warnings {
	oldRackMap := buildRackConfigMap(oldCluster)

	for idx := range newCluster.Spec.RackConfig.Racks {
		newRack := &newCluster.Spec.RackConfig.Racks[idx]
		newCfg := newRack.AerospikeConfig.Value

		oldCfg, exists := oldRackMap[newRack.ID]
		if !exists {
			continue
		}

		// Skip rack if checkpointing was not previously enabled on it.
		if asdbv1.GetIndexCheckpointPath(oldCfg) == "" {
			continue
		}

		// Path changed — warn and return; it affects all namespaces on this rack.
		if asdbv1.GetIndexCheckpointPath(newCfg) != asdbv1.GetIndexCheckpointPath(oldCfg) {
			return admission.Warnings{
				"index-checkpoint-path changed — checkpoint save will be skipped on any pod restart" +
					" triggered with this update",
			}
		}

		// Warn on the first namespace whose in-memory data layout changed.
		// Treat missing data-size as 0, matching GetInMemoryNsDataSizes in the controller.
		// This catches both plain data-size changes and switches between pure in-memory
		// and device/file-backed storage (which also invalidate the checkpoint).
		oldCheckpointedNSList := asdbv1.GetIndexCheckpointNamespaces(oldCfg)
		if len(oldCheckpointedNSList) == 0 {
			continue
		}

		oldCheckpointedNS := sets.NewString(oldCheckpointedNSList...)
		newNSMap := buildNamespaceMap(newCfg)

		for _, nsIface := range oldCfg[asdbv1.ConfKeyNamespace].([]interface{}) {
			nsConf, ok := nsIface.(map[string]interface{})
			if !ok {
				continue
			}

			name, _ := nsConf[asdbv1.ConfKeyName].(string)
			if !oldCheckpointedNS.Has(name) {
				continue
			}

			newNS, exists := newNSMap[name]
			if !exists {
				continue
			}

			oldDataSize, _ := asdbv1.GetNamespaceDataSize(nsConf)
			newDataSize, _ := asdbv1.GetNamespaceDataSize(newNS)

			if oldDataSize != newDataSize {
				return admission.Warnings{"data-size changed — checkpoint save will be skipped on pod restart"}
			}
		}
	}

	return nil
}

// buildRackConfigMap indexes a cluster's rack list by rack ID for O(1) lookup.
func buildRackConfigMap(cluster *asdbv1.AerospikeCluster) map[int]map[string]interface{} {
	result := make(map[int]map[string]interface{}, len(cluster.Spec.RackConfig.Racks))

	for idx := range cluster.Spec.RackConfig.Racks {
		rack := &cluster.Spec.RackConfig.Racks[idx]
		result[rack.ID] = rack.AerospikeConfig.Value
	}

	return result
}

// buildNamespaceMap indexes a rack's namespace list by name for O(1) lookup.
func buildNamespaceMap(aerospikeConfig map[string]interface{}) map[string]map[string]interface{} {
	nsList, _ := aerospikeConfig[asdbv1.ConfKeyNamespace].([]interface{})
	result := make(map[string]map[string]interface{}, len(nsList))

	for _, nsIface := range nsList {
		if nsConf, ok := nsIface.(map[string]interface{}); ok {
			if name, _ := nsConf[asdbv1.ConfKeyName].(string); name != "" {
				result[name] = nsConf
			}
		}
	}

	return result
}

// validateVersionChange runs the lib's upgrade check on an update from oldObject to newObject.
func validateVersionChange(oldObject, newObject *asdbv1.AerospikeCluster) error {
	outgoingVersion, err := asdbv1.GetImageVersion(oldObject.Spec.Image)
	if err != nil {
		return err
	}

	incomingVersion, err := asdbv1.GetImageVersion(newObject.Spec.Image)
	if err != nil {
		return err
	}

	incoming := configschema.Resolve(incomingVersion, newObject.Spec.ValidationPolicy)

	// The outgoing version may fall back if either the new or the old spec allows it.
	// The old spec counts because that version was admitted under it, so one update
	// can move to a version that has a schema and turn the fallback off.
	outgoingPolicy := newObject.Spec.ValidationPolicy
	if !asdbv1.IsConfigSchemaFallbackAllowed(outgoingPolicy) {
		outgoingPolicy = oldObject.Spec.ValidationPolicy
	}

	outgoing := configschema.Resolve(outgoingVersion, outgoingPolicy)

	// The lib's upgrade check needs a config schema for both versions, so it is skipped
	// when either version runs without one. Otherwise each version is passed as resolved:
	//   - unchanged, and the lib rejects it as before if it has no schema for it, or
	//   - as the fallback schema's version.
	// Passing the fallback's version gives the same result as the real one: a fallback
	// stays within the major version, and the lib's upgrade-jump rules only concern
	// versions older than 5.0, which the operator does not support.
	if outgoing.Skip || incoming.Skip {
		return nil
	}

	if err := asconfig.IsValidUpgrade(outgoing.SchemaVersion, incoming.SchemaVersion); err != nil {
		return fmt.Errorf("failed to start upgrade: %v", err)
	}

	return nil
}

// resolveConfigSchema decides how the aerospikeConfig of cluster, which runs the server
// version, is checked against a config schema, and returns the warning that goes with it.
func resolveConfigSchema(
	cluster *asdbv1.AerospikeCluster, version string,
) (configschema.SchemaResolution, admission.Warnings) {
	schema := configschema.Resolve(version, cluster.Spec.ValidationPolicy)

	switch {
	case schema.Skip:
		return schema, admission.Warnings{fmt.Sprintf(
			"aerospike server version %s has no config schema; aerospikeConfig is not validated and "+
				"every config change is applied by a rolling restart, because %s is enabled on the operator",
			version, asdbv1.AllowUnvalidatedVersionsEnvVar)}
	case schema.FellBack:
		return schema, admission.Warnings{configschema.FallbackWarning(version, schema.SchemaVersion)}
	}

	return schema, nil
}

func validate(aslog logr.Logger, cluster *asdbv1.AerospikeCluster) (admission.Warnings, error) {
	aslog.V(1).Info("Validate AerospikeCluster spec", "obj.Spec", cluster.Spec)

	var warnings admission.Warnings

	if err := validateImage(&cluster.Spec); err != nil {
		return warnings, err
	}

	// Validate Image version
	version, err := asdbv1.GetImageVersion(cluster.Spec.Image)
	if err != nil {
		return warnings, err
	}

	val, err := lib.CompareVersions(version, baseVersion)
	if err != nil {
		return warnings, fmt.Errorf("failed to check image version: %v", err)
	}

	if val < 0 {
		return warnings, fmt.Errorf(
			"image version %s not supported. Base version %s", version,
			baseVersion,
		)
	}

	// Only the config schema check uses schema. Version gates keep using version.
	schema, schemaWarnings := resolveConfigSchema(cluster, version)
	warnings = append(warnings, schemaWarnings...)

	err = validateInitVersionGatedFeatures(cluster)
	if err != nil {
		return warnings, err
	}

	err = validateOperation(cluster)
	if err != nil {
		return warnings, err
	}

	// Validate preview features
	expWarns, err := validatePreviewFeatures(cluster, version, schema)
	warnings = append(warnings, expWarns...)

	if err != nil {
		return warnings, err
	}

	// Validate rackConfig
	warns, err := validateRackConfig(aslog, cluster, version, schema)

	warnings = append(warnings, warns...)
	if err != nil {
		return warnings, err
	}

	err = validateEnforceFIPS(&cluster.Spec)
	if err != nil {
		return warnings, err
	}

	// Federal images always run in FIPS mode and have no enforce-fips setting.
	fips := asdbv1.IsFederal(cluster.Spec.Image) || asdbv1.IsFIPSEnforced(&cluster.Spec)

	// Racks can't override network, so the cluster config is enough.
	warns, err = validation.ValidateTLSProtocolsMode(fips, cluster.Spec.AerospikeConfig.Value)
	warnings = append(warnings, warns...)

	if err != nil {
		return warnings, err
	}

	// Validate MaxUnavailable for PodDisruptionBudget.
	// Must run after validateAerospikeConfig so that replication-factor values have
	// already been schema-validated (e.g. zero or negative RF is caught first).
	warns, err = validateMaxUnavailable(cluster)
	warnings = append(warnings, warns...)

	if err != nil {
		return warnings, err
	}

	// Validate resource and limit
	err = validatePodSpecResourceAndLimits(aslog, cluster)
	if err != nil {
		return warnings, err
	}

	// Validate access control
	err = validateAccessControl(aslog, cluster)
	if err != nil {
		return warnings, err
	}

	if err := validateClientCertSpec(cluster); err != nil {
		return warnings, err
	}

	warns = validateDeprecatedFields(cluster)
	warnings = append(warnings, warns...)

	if err := validateNetworkPolicy(cluster); err != nil {
		return warnings, err
	}

	// Validate Sidecars
	if err := validatePodSpec(cluster); err != nil {
		return warnings, err
	}

	return warnings, validateSCNamespaces(cluster)
}

func validateAccessControlCreate(
	aerospikeClusterSpec *asdbv1.AerospikeClusterSpec,
) error {
	enabled, err := asdbv1.IsSecurityEnabled(aerospikeClusterSpec.AerospikeConfig.Value)
	if err != nil {
		return err
	}

	if !enabled && aerospikeClusterSpec.AerospikeAccessControl != nil {
		// Security is disabled however access control is specified.
		return fmt.Errorf("security is disabled but access control is specified")
	}

	return nil
}

func validateAccessControlUpdate(
	oldSpec *asdbv1.AerospikeClusterSpec,
	newSpec *asdbv1.AerospikeClusterSpec,
) error {
	if reflect.DeepEqual(oldSpec.AerospikeAccessControl, newSpec.AerospikeAccessControl) {
		return nil
	}

	if newSpec.AerospikeAccessControl == nil && oldSpec.AerospikeAccessControl != nil {
		return fmt.Errorf("aerospikeAccessControl cannot be removed once set")
	}

	desiredSecurityEnabled, err := asdbv1.IsSecurityEnabled(newSpec.AerospikeConfig.Value)
	if err != nil {
		return err
	}

	// ACL changes are only allowed when security is enabled
	if !desiredSecurityEnabled {
		return fmt.Errorf("aerospikeAccessControl cannot be updated when security is disabled")
	}

	var oldUsers, newUsers []asdbv1.AerospikeUserSpec
	if oldSpec.AerospikeAccessControl != nil {
		oldUsers = oldSpec.AerospikeAccessControl.Users
	}

	if newSpec.AerospikeAccessControl != nil {
		newUsers = newSpec.AerospikeAccessControl.Users
	}

	return validateUsersAuthModeUpdate(oldUsers, newUsers)
}

// validateImageUpdate checks an image change between the enterprise and federal editions.
// It returns nil for any other image change.
func validateImageUpdate(oldSpec, newSpec *asdbv1.AerospikeClusterSpec) error {
	oldImage := oldSpec.Image
	newImage := newSpec.Image

	// Moving to federal is allowed only from a UBI image with enforce-fips true.
	// A federal to enterprise upgrade leaves the cluster in this state.
	// So going back to federal works both during that upgrade and after it completes.
	// A cluster created as UBI with enforce-fips true can also move to federal.
	// validateEnforceFIPS allows enforce-fips true only on a UBI image, so checking enforce-fips is enough.
	if asdbv1.IsEnterprise(oldImage) && asdbv1.IsFederal(newImage) && !asdbv1.IsFIPSEnforced(oldSpec) {
		return fmt.Errorf(
			"enterprise to federal edition upgrade is allowed only from a UBI image with service.%s set to true",
			asdbv1.ConfKeyEnforceFIPS,
		)
	}

	if asdbv1.IsFederal(oldImage) && asdbv1.IsEnterprise(newImage) {
		return validateFederalToEnterpriseUpdate(newSpec)
	}

	return nil
}

// validateFederalToEnterpriseUpdate allows a federal to enterprise image change only to a UBI image
// with service.enforce-fips set to true. The federal image always runs in FIPS mode.
// Only the UBI enterprise image can run in FIPS mode.
func validateFederalToEnterpriseUpdate(newSpec *asdbv1.AerospikeClusterSpec) error {
	if !asdbv1.IsUBIImage(newSpec.Image) {
		return fmt.Errorf(
			"federal to enterprise edition upgrade requires a UBI image (image name containing %q)",
			asdbv1.UBIRepoSuffix,
		)
	}

	if !asdbv1.IsFIPSEnforced(newSpec) {
		return fmt.Errorf(
			"federal to enterprise edition upgrade is allowed only in FIPS mode: set service.%s to true",
			asdbv1.ConfKeyEnforceFIPS,
		)
	}

	return nil
}

// validateFederalUpgradeInProgress keeps service.enforce-fips true until a federal to enterprise upgrade completes.
// Users created on a federal image still have a password, which works once the server is not in FIPS mode.
// The operator disables password login for them during the upgrade.
// The status image stays federal until the upgrade completes. Going back to federal is still allowed.
func validateFederalUpgradeInProgress(newSpec *asdbv1.AerospikeClusterSpec, statusImage string) error {
	if asdbv1.IsFederal(statusImage) && asdbv1.IsEnterprise(newSpec.Image) && !asdbv1.IsFIPSEnforced(newSpec) {
		return fmt.Errorf(
			"service.%s must stay true until the federal to enterprise edition upgrade completes",
			asdbv1.ConfKeyEnforceFIPS,
		)
	}

	return nil
}

// validateEnforceFIPS allows service.enforce-fips true only with a UBI enterprise image.
// Other enterprise images have no FIPS module, so the server would not start.
// Federal images ignore enforce-fips, so any value is allowed.
func validateEnforceFIPS(spec *asdbv1.AerospikeClusterSpec) error {
	if asdbv1.IsFederal(spec.Image) || asdbv1.IsUBIImage(spec.Image) {
		return nil
	}

	if asdbv1.IsFIPSEnforced(spec) {
		return fmt.Errorf(
			"service.%s can be true only with a UBI enterprise image (image name containing %q)",
			asdbv1.ConfKeyEnforceFIPS, asdbv1.UBIRepoSuffix,
		)
	}

	return nil
}

func validateOperation(cluster *asdbv1.AerospikeCluster) error {
	// Nothing to validate if no operation
	if len(cluster.Spec.Operations) == 0 {
		return nil
	}

	if cluster.Status.AerospikeConfig == nil {
		return fmt.Errorf("operation cannot be added during aerospike cluster creation")
	}

	return nil
}

func validateSCNamespaces(cluster *asdbv1.AerospikeCluster) error {
	scNamespaceSet := sets.NewString()

	for idx := range cluster.Spec.RackConfig.Racks {
		rack := &cluster.Spec.RackConfig.Racks[idx]
		tmpSCNamespaceSet := sets.NewString()

		nsList := rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
		for _, nsConfInterface := range nsList {
			nsConf := nsConfInterface.(map[string]interface{})

			isEnabled := asdbv1.IsNSSCEnabled(nsConf)
			if isEnabled {
				tmpSCNamespaceSet.Insert(nsConf[asdbv1.ConfKeyName].(string))

				if validation.IsInMemoryNamespace(nsConf) {
					if err := validateSCInMemoryNamespace(nsConf, rack.AerospikeConfig.Value); err != nil {
						return err
					}
				}
			}
		}

		if idx == 0 {
			scNamespaceSet = tmpSCNamespaceSet
			continue
		}

		if !scNamespaceSet.Equal(tmpSCNamespaceSet) {
			return fmt.Errorf("SC namespaces list is different for different racks. All racks should have same SC namespaces")
		}
	}

	return nil
}

// validateSCInMemoryNamespace enforces checkpointing durability rules for a namespace
// that combines strong-consistency: true with storage-engine.type = "memory".
//
//	Pure in-memory (no devices or files in storage-engine):
//	  - service.index-checkpoint-path MUST be set in the rack's aerospikeConfig.
//	  - skip-checkpoint MUST NOT be set on this namespace.
//
//	Device/file-backed in-memory (devices or files present):
//	  - skip-checkpoint may be freely set.
//	  - index-checkpoint-path is not required.
func validateSCInMemoryNamespace(nsConf, aerospikeConfig map[string]interface{}) error {
	// A memory namespace backed by devices or files has persistent storage
	storageConf, _ := nsConf[asdbv1.ConfKeyStorageEngine].(map[string]interface{})
	if _, hasDevices := storageConf["devices"]; hasDevices {
		return nil
	}

	if _, hasFiles := storageConf["files"]; hasFiles {
		return nil
	}

	nsName, _ := nsConf[asdbv1.ConfKeyName].(string)

	// index-checkpoint-path is mandatory for data durability on a pure in-memory SC namespace.
	// Checkpointing is only available on server >= MinVersion for PreviewFeatureIndexCheckpoint.
	if asdbv1.GetIndexCheckpointPath(aerospikeConfig) == "" {
		return fmt.Errorf(
			"namespace %q is a pure in-memory SC namespace: "+
				"either enable checkpointing (requires server >= %s) "+
				"or back the namespace with persistent storage (add devices or files to storage-engine)",
			nsName, asdbv1.PreviewFeatureVersions[asdbv1.PreviewFeatureIndexCheckpoint].MinVersion,
		)
	}

	// skip-checkpoint would bypass the save that is required for durability on this namespace.
	if asdbv1.IsCheckpointSkipped(nsConf) {
		return fmt.Errorf(
			"namespace %q is a pure in-memory SC namespace: "+
				"skip-checkpoint cannot be set (checkpointing is required for data durability)",
			nsName,
		)
	}

	return nil
}

func validateOperatorClientCert(clientCert *asdbv1.AerospikeOperatorClientCertSpec) error {
	if (clientCert.SecretCertSource == nil) == (clientCert.CertPathInOperator == nil) {
		return fmt.Errorf(
			"either `secretCertSource` or `certPathInOperator` must be set in `operatorClientCertSpec` but not"+
				" both: %+v",
			clientCert,
		)
	}

	if clientCert.SecretCertSource != nil {
		if (clientCert.SecretCertSource.ClientCertFilename == "") != (clientCert.SecretCertSource.ClientKeyFilename == "") {
			return fmt.Errorf(
				"both `clientCertFilename` and `clientKeyFilename` should be either set or not set in"+
					" `secretCertSource`: %+v",
				clientCert.SecretCertSource,
			)
		}

		if (clientCert.SecretCertSource.CaCertsFilename != "") && (clientCert.SecretCertSource.CaCertsSource != nil) {
			return fmt.Errorf(
				"both `caCertsFilename` or `caCertsSource` cannot be set in `secretCertSource`: %+v",
				clientCert.SecretCertSource,
			)
		}
	}

	if clientCert.CertPathInOperator != nil &&
		(clientCert.CertPathInOperator.ClientCertPath == "") != (clientCert.CertPathInOperator.ClientKeyPath == "") {
		return fmt.Errorf(
			"both `clientCertPath` and `clientKeyPath` should be either set or not set in `certPathInOperator"+
				"`: %+v",
			clientCert.CertPathInOperator,
		)
	}

	if !asdbv1.IsClientCertConfigured(clientCert) {
		return fmt.Errorf("operator client cert is not configured")
	}

	return nil
}

// warnOperatorClientCertSecretNamespace returns admission warnings when the deprecated
// secretNamespace field is used in operator client cert or CA cert source.
func warnOperatorClientCertSecretNamespace(spec *asdbv1.AerospikeOperatorClientCertSpec) admission.Warnings {
	if spec == nil || spec.SecretCertSource == nil {
		return nil
	}

	var warnings admission.Warnings

	//nolint:staticcheck // SA1019: intentionally read deprecated SecretNamespace to emit admission warning
	if spec.SecretCertSource.SecretNamespace != "" {
		warnings = append(warnings,
			"operatorClientCert.secretCertSource.secretNamespace is deprecated: use secrets in the same"+
				" namespace as the AerospikeCluster. Omit this field. This will be removed in future versions.")
	}

	//nolint:staticcheck // SA1019: intentionally read deprecated SecretNamespace to emit admission warning
	if spec.SecretCertSource.CaCertsSource != nil && spec.SecretCertSource.CaCertsSource.SecretNamespace != "" {
		warnings = append(warnings,
			"operatorClientCert.secretCertSource.caCertsSource.secretNamespace is deprecated: use secrets in"+
				" the same namespace as the AerospikeCluster. Omit this field. This will be blocked in future versions.")
	}

	return warnings
}

// warnValidationPolicySkipXdrDlogFileValidate returns an admission warning when the deprecated
// skipXdrDlogFileValidate field is set. This field is no longer in use and will be removed in future versions.
func warnValidationPolicySkipXdrDlogFileValidate(validationPolicy *asdbv1.ValidationPolicySpec) admission.Warnings {
	//nolint:staticcheck // SA1019: intentionally read deprecated SkipXdrDlogFileValidate to emit admission warning
	if validationPolicy == nil || !validationPolicy.SkipXdrDlogFileValidate {
		return nil
	}

	return admission.Warnings{
		"validationPolicy.skipXdrDlogFileValidate is deprecated: this field is no longer in use. " +
			"This will be removed in future versions.",
	}
}

func validateDeprecatedFields(cluster *asdbv1.AerospikeCluster) (warnings admission.Warnings) {
	warns := warnOperatorClientCertSecretNamespace(cluster.Spec.OperatorClientCertSpec)
	warnings = append(warnings, warns...)

	warns = warnValidationPolicySkipXdrDlogFileValidate(cluster.Spec.ValidationPolicy)
	warnings = append(warnings, warns...)

	return warnings
}

func validateClientCertSpec(cluster *asdbv1.AerospikeCluster) error {
	networkConf, networkConfExist := cluster.Spec.AerospikeConfig.Value[asdbv1.ConfKeyNetwork]
	if !networkConfExist {
		return fmt.Errorf("aerospikeConfig.network cannot be nil")
	}

	serviceConf, serviceConfExists := networkConf.(map[string]interface{})[asdbv1.ConfKeyNetworkService]
	if !serviceConfExists {
		return fmt.Errorf("aerospikeConfig.network.service cannot be nil")
	}

	serviceConfMap := serviceConf.(map[string]interface{})

	isPKIOnlyEnabled := hasPKIOnlyUser(&cluster.Spec)

	// PKIOnly mode requires mTLS configuration
	if isPKIOnlyEnabled {
		// Validate that service TLS is enabled (tls-name must be set)
		if _, tlsEnabled := serviceConfMap[asdbv1.ConfKeyTLSName]; !tlsEnabled {
			return fmt.Errorf("PKIOnly authMode requires Aerospike cluster to be mTLS enabled")
		}
	}

	tlsAuthenticateClientConfig, ok := serviceConfMap["tls-authenticate-client"]
	if !ok {
		// tls-authenticate-client not set - mutation webhook will default to "any" if TLS is enabled
		// If any user has PKIOnly mode and TLS is not enabled, we already returned error above
		return nil
	}

	switch {
	case reflect.DeepEqual("false", tlsAuthenticateClientConfig):
		// tls-authenticate-client: false is not allowed when any user has PKIOnly mode
		if isPKIOnlyEnabled {
			return fmt.Errorf("tls-authenticate-client cannot be 'false' when any user has PKIOnly authMode," +
				" it should be 'any' or a list of specific client names")
		}

		return nil
	case reflect.DeepEqual("any", tlsAuthenticateClientConfig):
		if cluster.Spec.OperatorClientCertSpec == nil {
			return fmt.Errorf("operator client cert is not specified")
		}

		if err := validateOperatorClientCert(cluster.Spec.OperatorClientCertSpec); err != nil {
			return err
		}

		return nil
	default:
		// tls-authenticate-client is a list of specific client names
		if cluster.Spec.OperatorClientCertSpec == nil {
			return fmt.Errorf("operator client cert is not specified")
		}

		if cluster.Spec.OperatorClientCertSpec.TLSClientName == "" {
			return fmt.Errorf("operator TLSClientName is not specified")
		}

		// When PKIOnly is used with tls-authenticate-client as a list,
		// TLSClientName must be "admin" for the operator to authenticate as admin user
		if isPKIOnlyEnabled && cluster.Spec.OperatorClientCertSpec.TLSClientName != asdbv1.AdminUsername {
			return fmt.Errorf("PKIOnly authMode with tls-authenticate-client as a list requires "+
				"operatorClientCertSpec.tlsClientName to be '%s'", asdbv1.AdminUsername)
		}

		if err := validateOperatorClientCert(cluster.Spec.OperatorClientCertSpec); err != nil {
			return err
		}
	}

	return nil
}

func validateRackUpdate(
	aslog logr.Logger, oldObj, newObj *asdbv1.AerospikeCluster,
) error {
	if reflect.DeepEqual(newObj.Spec.RackConfig, oldObj.Spec.RackConfig) {
		return nil
	}

	forceBlockFromRosterChanged := false

	// Need to exclude a default rack with default rack ID. No need to check here,
	// user should not provide or update default rackID
	// Also when user add new rackIDs old default will be removed by reconciler.
	for rackIdx := range oldObj.Spec.RackConfig.Racks {
		oldRack := oldObj.Spec.RackConfig.Racks[rackIdx]

		for specIdx := range newObj.Spec.RackConfig.Racks {
			newRack := newObj.Spec.RackConfig.Racks[specIdx]
			if oldRack.ID == newRack.ID {
				if oldRack.NodeName != newRack.NodeName ||
					oldRack.RackLabel != newRack.RackLabel ||
					oldRack.Region != newRack.Region ||
					oldRack.Zone != newRack.Zone {
					return fmt.Errorf(
						"old RackConfig (NodeName, RackLabel, Region, Zone) cannot be updated. Old rack %v, new rack %v",
						oldRack, newRack,
					)
				}

				if len(oldRack.AerospikeConfig.Value) != 0 || len(newRack.AerospikeConfig.Value) != 0 {
					var rackStatusConfig *asdbv1.AerospikeConfigSpec

					for statusIdx := range newObj.Status.RackConfig.Racks {
						statusRack := newObj.Status.RackConfig.Racks[statusIdx]
						if statusRack.ID == newRack.ID {
							rackStatusConfig = &statusRack.AerospikeConfig
							break
						}
					}

					// Validate aerospikeConfig update
					if err := validateAerospikeConfigUpdate(
						aslog, &newRack.AerospikeConfig, &oldRack.AerospikeConfig,
						rackStatusConfig,
					); err != nil {
						return fmt.Errorf(
							"invalid update in Rack(ID: %d) aerospikeConfig: %v",
							oldRack.ID, err,
						)
					}
				}

				if len(oldRack.Storage.Volumes) != 0 || len(newRack.Storage.Volumes) != 0 {
					// Storage might have changed
					oldStorage := oldRack.Storage
					newStorage := newRack.Storage

					// Storage update is allowed only when rack revision is changed.
					// In case of the same rack revision, check for storage update
					if oldRack.Revision == newRack.Revision {
						if err := validateStorageSpecChange(&oldStorage, &newStorage); err != nil {
							return fmt.Errorf(
								"rack storage config cannot be updated: %v", err,
							)
						}
					} else {
						// Even if revision changed, validate against current status storage
						// for the same rack ID to prevent "revision bump and rollback" bypass
						var statusStorage *asdbv1.AerospikeStorageSpec

						for idx := range oldObj.Status.RackConfig.Racks {
							if oldObj.Status.RackConfig.Racks[idx].ID == newRack.ID &&
								oldObj.Status.RackConfig.Racks[idx].Revision == newRack.Revision {
								statusStorage = &oldObj.Status.RackConfig.Racks[idx].Storage
								break
							}
						}

						if statusStorage != nil {
							if err := validateStorageSpecChange(statusStorage, &newStorage); err != nil {
								return fmt.Errorf(
									"old rack with same revision %s already exists with different storage "+
										"config: %v", newRack.Revision, err)
							}
						}
					}
				}

				if oldRack.ForceBlockFromRoster != newRack.ForceBlockFromRoster {
					forceBlockFromRosterChanged = true
				}

				break
			}
		}
	}

	if forceBlockFromRosterChanged {
		return validateForceBlockFromRosterUpdate(newObj)
	}

	return nil
}

func validateForceBlockFromRosterUpdate(newObj *asdbv1.AerospikeCluster) error {
	if newObj.Status.AerospikeConfig == nil {
		return fmt.Errorf("status is not updated yet, cannot change forceBlockFromRoster in rack")
	}

	racksBlockedFromRosterInSpec := sets.New[int]()
	racksBlockedFromRosterInStatus := sets.New[int]()

	for idx := range newObj.Spec.RackConfig.Racks {
		rack := newObj.Spec.RackConfig.Racks[idx]
		if asdbv1.GetBool(rack.ForceBlockFromRoster) {
			racksBlockedFromRosterInSpec.Insert(rack.ID)
		}
	}

	for idx := range newObj.Status.RackConfig.Racks {
		rack := newObj.Status.RackConfig.Racks[idx]
		if asdbv1.GetBool(rack.ForceBlockFromRoster) {
			racksBlockedFromRosterInStatus.Insert(rack.ID)
		}
	}

	remainingRacks := len(newObj.Status.RackConfig.Racks) - len(racksBlockedFromRosterInSpec)
	if err := validateRackCountConstraints(remainingRacks, &newObj.Spec.RackConfig); err != nil {
		return err
	}

	desiredRacksBlockedFromRoster := racksBlockedFromRosterInSpec.Difference(racksBlockedFromRosterInStatus)
	if len(desiredRacksBlockedFromRoster) > 1 {
		return fmt.Errorf("the forceBlockFromRoster flag can be applied to only one rack at a time")
	}

	return nil
}

// validateParallelScaleDownToggle blocks disabling EnableParallelScaleDownAcrossRacks
// while a scale-down is in flight; enabling is always safe.
//
// Enabling mid-scale-down is harmless — quiesce is idempotent and no pods are
// annotated yet. Disabling mid-scale-down is unsafe: already-quiesced pods carry
// QuiesceAnnotation and reconcileQuiesceUndo stops running, leaving them
// permanently quiesced.
//
// "In flight" is detected by scaleDownInFlight which covers three cases:
//   - Total size decrease       (status.Size > spec.Size)
//   - Rack deletion/replacement (rack ID present in status but absent from spec)
//   - Per-rack scale-down       (rack topology shrinks even if total size is unchanged,
//     e.g. adding a rack while keeping spec.Size the same)
func validateParallelScaleDownToggle(oldObj, newObj *asdbv1.AerospikeCluster) error {
	oldEnabled := ptr.Deref(oldObj.Spec.RackConfig.EnableParallelScaleDownAcrossRacks, false)
	newEnabled := ptr.Deref(newObj.Spec.RackConfig.EnableParallelScaleDownAcrossRacks, false)

	// Enabling (false → true) or unchanged: nothing to do.
	if !oldEnabled || newEnabled {
		return nil
	}

	// Disabling (true → false): deny if any scale-down is already in flight.
	if scaleDownInFlight(oldObj) {
		return fmt.Errorf(
			"cannot disable enableParallelScaleDownAcrossRacks: scale-down is already in progress; " +
				"wait for the cluster to reach its desired state before disabling the flag",
		)
	}

	return nil
}

// scaleDownInFlight reports whether a scale-down (or rack deletion/replacement)
// is currently in progress, meaning pods may already carry QuiesceAnnotation.
//
// Two checks are performed in two passes:
//  1. Build a map of spec rack ID → effective pod count from the spec topology.
//  2. Sweep status racks: a status rack missing from spec (deletion/replacement)
//     or whose effective count exceeds the spec count (per-rack shrink) indicates
//     an in-flight operation.
func scaleDownInFlight(obj *asdbv1.AerospikeCluster) bool {
	specRacks := obj.Spec.RackConfig.Racks
	statusRacks := obj.Status.RackConfig.Racks

	// Status not yet written (fresh cluster) — nothing can be in flight.
	if len(statusRacks) == 0 {
		return false
	}

	// Pass 1: build spec effective size per rack ID.
	specTopology := asdbv1.DistributeItems(obj.Spec.Size, utils.Len32(specRacks))
	specSizeByID := make(map[int]int32, len(specRacks))

	for i := range specRacks {
		specSizeByID[specRacks[i].ID] = specTopology[i]
	}

	// Pass 2: single sweep over status racks checks both conditions:
	//   !inSpec            → rack deletion/replacement in flight
	//   statusSize > spec  → per-rack scale-down in flight (e.g. rack added at same total size)
	statusTopology := asdbv1.DistributeItems(obj.Status.Size, utils.Len32(statusRacks))

	for i := range statusRacks {
		specSize, inSpec := specSizeByID[statusRacks[i].ID]
		if !inSpec || statusTopology[i] > specSize {
			return true
		}
	}

	return false
}

func validateConcurrentRackRevisions(oldObj, newObj *asdbv1.AerospikeCluster) error {
	// Group racks by ID to check for concurrent revisions across all three sources:
	// 1. Old Status
	// 2. Old Spec
	// 3. New Spec
	rackRevisions := make(map[int]sets.Set[string])

	addRackRevision := func(racks []asdbv1.Rack) {
		for idx := range racks {
			if rackRevisions[racks[idx].ID] == nil {
				rackRevisions[racks[idx].ID] = sets.New[string]()
			}

			rackRevisions[racks[idx].ID] = rackRevisions[racks[idx].ID].Insert(racks[idx].Revision)
		}
	}

	addRackRevision(oldObj.Status.RackConfig.Racks)
	addRackRevision(oldObj.Spec.RackConfig.Racks)
	addRackRevision(newObj.Spec.RackConfig.Racks)

	// Check if any rack has more than 2 concurrent revisions
	for rackID, revisions := range rackRevisions {
		if len(revisions) > 2 {
			return fmt.Errorf("rack %d has %d concurrent revisions (%v). "+
				"Maximum allowed is 2 (old + new). "+
				"Wait for the current migration to complete before starting a new one",
				rackID, len(revisions), revisions.UnsortedList())
		}
	}

	return nil
}

// validateRackRevisionChange rejects a rack revision change that would leave too few
// nodes standing while a rack's pods are replaced.
//
// The sizing inputs are spec-only: newObj.Spec.Size, the rack count and the batch describe
// the cluster the user is asking for, which is the topology the reconciler will roll. The
// gate additionally reads oldObj.Status.RackConfig so an in-flight migration keeps the
// check armed. SC replication-factor <= 1 is rejected for both strategies and any batch.
// A step that leaves no node up (size 1, or one rack replaced in a single batch) is rejected
// in AP and SC, and the survivors floor and roster-majority checks are SC only
// (pkg/validation already allows AP size < RF); those three apply to ScaleDownFirst only.
// The worst batch is the first rack: DistributeItems always gives it the most pods.
// Whether a batch may leave an SC rack together is checked for both strategies by
// validateRevisionUpdateBatchSize, which applies the rack rules of rollingUpdateBatchSize.
func validateRackRevisionChange(oldObj, newObj *asdbv1.AerospikeCluster) error {
	const notAllowed = "rack revision change is not allowed"

	// A metadata-only update (finalizer add or removal, a label, a no-op re-apply) cannot
	// change the plan the previous admission already vetted, so there is nothing new to
	// check. The status comparison below would otherwise keep re-running the whole check on
	// every such write for as long as a migration is in flight.
	//
	// Deleting the cluster is the case that matters. cleanUpAndRemoveFinalizer strips the
	// finalizer with an ordinary Update, which this webhook sees like any other, and there
	// is no metadata-only API call to exempt it:
	//
	//	1. a cluster is running on a build that predates this check, and a rack revision is
	//	   bumped to a spec that would not pass it
	//	2. the operator is upgraded while that migration is still rolling
	//	3. kubectl delete -> the finalizer Update is rejected -> the cluster never finishes
	//	   deleting, and someone has to edit finalizers by hand to free it
	//
	// Comparing the spec first keeps that path open: the stored spec was admitted once, and
	// an update that does not touch it cannot have invalidated that verdict.
	if reflect.DeepEqual(oldObj.Spec, newObj.Spec) {
		return nil
	}

	// New racks and non-revision updates are not a rack revision change.
	if !hasRackRevisionChange(
		oldObj.Status.RackConfig.Racks, oldObj.Spec.RackConfig.Racks, newObj.Spec.RackConfig.Racks,
	) {
		return nil
	}

	rackConfig := &newObj.Spec.RackConfig
	scaleUpFirst := rackConfig.GetRevisionUpdateStrategyType().IsScaleUpFirst()

	leaving := podsLeavingFirstRack(newObj)
	survivors := newObj.Spec.Size - leaving

	// AP and SC, ScaleDownFirst only: a step must leave at least one node up. AP drains each
	// leaving pod to the survivors, so one is enough there; SC has stricter floors below.
	if !scaleUpFirst && survivors < 1 {
		return fmt.Errorf("%s: %d of %d nodes would go down at once, so no node would remain; lower "+
			"spec.rackConfig.revisionUpdateStrategy.batchSize or use ScaleUpFirst", notAllowed, leaving, newObj.Spec.Size)
	}

	// Rejecting on the first namespace that breaks a rule means every namespace has to
	// satisfy every rule. All rules are SC only: AP has no roster and drains to survivors
	// before each pod is removed.
	for nsName, conf := range getNsConfForNamespaces(rackConfig) {
		if !conf.scEnabled {
			continue
		}

		// Both strategies, whatever the batch: every old pod is the only roster-master for
		// some partitions, even after new pods join, so removing it makes them unavailable
		// and scale-down rolls back.
		if conf.replicationFactor <= 1 {
			return fmt.Errorf(
				"%s: namespace %q has replication-factor %d, so no replica remains while pods are replaced",
				notAllowed, nsName, conf.replicationFactor,
			)
		}

		// Scale-up-first keeps the live count at or above spec.size. The floors below
		// assume a batch of pods leaves before any new pod exists. Its batch still leaves
		// together; validateRevisionUpdateBatchSize keeps that safe for SC.
		if scaleUpFirst {
			continue
		}

		if int(survivors) < conf.replicationFactor {
			return fmt.Errorf(
				"%s: %d of %d nodes would go down, leaving %d for strong-consistency "+
					"namespace %q (needs replication-factor %d)",
				notAllowed, leaving, newObj.Spec.Size, survivors, nsName, conf.replicationFactor,
			)
		}

		if survivors <= newObj.Spec.Size/2 {
			return fmt.Errorf(
				"%s: %d of %d nodes would go down, leaving %d, which is not a majority of "+
					"the strong-consistency roster",
				notAllowed, leaving, newObj.Spec.Size, survivors,
			)
		}
	}

	return nil
}

// hasRackRevisionChange is true when an existing rack's revision changed, judged against
// both the previously admitted spec and the last reconciled status.
//
// The status arm matters because a migration spans many reconcile passes while
// status.RackConfig is written only on a fully successful reconcile. Mid-migration the spec
// revision is already the new value while the status revision is still the old one, so an
// old-spec-to-new-spec diff alone sees no change, and a follow-up update — a pure resize,
// say — would skip the check entirely while pods are still being replaced.
//
// Racks are keyed by ID rather than list position, because status may order them
// differently from spec. A rack in neither the old spec nor the status is newly added and
// is not a rack revision change. A revert counts: it still replaces every pod in the rack.
func hasRackRevisionChange(statusRacks, oldSpecRacks, newSpecRacks []asdbv1.Rack) bool {
	oldSpecRevisions := revisionsByRackID(oldSpecRacks)
	statusRevisions := revisionsByRackID(statusRacks)

	for idx := range newSpecRacks {
		rack := &newSpecRacks[idx]

		// This update changes the rack's revision.
		if oldRevision, existed := oldSpecRevisions[rack.ID]; existed && oldRevision != rack.Revision {
			return true
		}

		// A migration for this rack is still in flight: the pods the operator has actually
		// reconciled are at the status revision, not the spec one.
		if reconciled, existed := statusRevisions[rack.ID]; existed && reconciled != rack.Revision {
			return true
		}
	}

	return false
}

// revisionsByRackID indexes racks by ID. IDs are unique in both spec and status, since
// validateRackUpdate rejects duplicates.
func revisionsByRackID(racks []asdbv1.Rack) map[int]string {
	revisions := make(map[int]string, len(racks))

	for idx := range racks {
		revisions[racks[idx].ID] = racks[idx].Revision
	}

	return revisions
}

// podsLeavingFirstRack is the largest delete batch in the cluster. DistributeItems
// gives spec index 0 the most pods, exactly ceil(size/racks), so the first rack's
// size is all that is needed and the full topology is not worth building.
//
// The rack count is floored at 1 so the division is always safe. Reaching here
// requires hasRackRevisionChange to have found a changed rack, which is only possible
// when spec.rackConfig.racks is non-empty, and the mutating webhook's
// setDefaultRackConf injects the default rack before that anyway. The floor therefore
// only matters to direct callers such as unit tests, where it degenerates to treating
// the whole cluster as one rack.
func podsLeavingFirstRack(cluster *asdbv1.AerospikeCluster) int32 {
	racks := max(utils.Len32(cluster.Spec.RackConfig.Racks), 1)

	// Mirrors DistributeItems: every rack gets size/racks pods, then the remainder is
	// handed out one pod at a time starting at index 0. So the first rack takes one
	// extra whenever the split is uneven, which is both why it is the largest rack and
	// why ceil(size/racks) is its exact pod count.
	//
	//	size 6 over 3 racks -> [2, 2, 2], first rack 2 (no remainder)
	//	size 7 over 3 racks -> [3, 2, 2], first rack 3 (remainder 1 goes to index 0)
	firstRackSize := cluster.Spec.Size / racks
	if cluster.Spec.Size%racks != 0 {
		firstRackSize++
	}

	// The revision batch as the reconciler resolves it, capped at the rack size.
	return min(cluster.Spec.RackConfig.GetRevisionUpdateBatchCount(firstRackSize), firstRackSize)
}

// validateAccessControl checks the roles and users in spec.aerospikeAccessControl.
// It also checks that the Enterprise server version supports PKIOnly users.
func validateAccessControl(_ logr.Logger, cluster *asdbv1.AerospikeCluster) error {
	if _, err := asdbv1.IsAerospikeAccessControlValid(&cluster.Spec); err != nil {
		return err
	}

	return validatePKIAuthSupportForEE(&cluster.Spec)
}

func validatePodSpecResourceAndLimits(_ logr.Logger, cluster *asdbv1.AerospikeCluster) error {
	checkResourcesLimits := false

	if err := validateResourceAndLimits(
		cluster.Spec.PodSpec.AerospikeContainerSpec.Resources, false,
	); err != nil {
		return err
	}

	for idx := range cluster.Spec.RackConfig.Racks {
		rack := &cluster.Spec.RackConfig.Racks[idx]
		if rack.Storage.CleanupThreads != asdbv1.AerospikeVolumeSingleCleanupThread {
			checkResourcesLimits = true
			break
		}
	}

	if checkResourcesLimits && cluster.Spec.PodSpec.AerospikeInitContainerSpec == nil {
		return fmt.Errorf(
			"init container spec should have resources.Limits set if CleanupThreads is more than 1",
		)
	}

	if cluster.Spec.PodSpec.AerospikeInitContainerSpec != nil {
		return validateResourceAndLimits(cluster.Spec.PodSpec.AerospikeInitContainerSpec.Resources, checkResourcesLimits)
	}

	return nil
}

func validateResourceAndLimits(
	resources *v1.ResourceRequirements, checkResourcesLimits bool,
) error {
	if checkResourcesLimits {
		if resources == nil || resources.Limits == nil {
			return fmt.Errorf(
				"resources.Limits for init container cannot be empty if CleanupThreads is being set more than 1",
			)
		}
	} else if resources == nil {
		return nil
	}

	if resources.Limits != nil && resources.Requests != nil &&
		((resources.Limits.Cpu().Cmp(*resources.Requests.Cpu()) < 0) ||
			(resources.Limits.Memory().Cmp(*resources.Requests.Memory()) < 0)) {
		return fmt.Errorf(
			"resources.Limits cannot be less than resource.Requests. Resources %v",
			resources,
		)
	}

	return nil
}

func validateRackConfig(aslog logr.Logger, cluster *asdbv1.AerospikeCluster,
	version string, schema configschema.SchemaResolution) (admission.Warnings, error) {
	var warnings admission.Warnings

	// If EnableRackIDOverride is enabled, only single rack is allowed
	if asdbv1.GetBool(cluster.Spec.EnableRackIDOverride) {
		rackCount := len(cluster.Spec.RackConfig.Racks)
		if rackCount > 1 {
			return warnings, fmt.Errorf(
				"enableRackIDOverride requires a single rack configuration, but %d racks are specified",
				rackCount,
			)
		}

		// Warn if namespaces is empty when EnableRackIDOverride is set
		if len(cluster.Spec.RackConfig.Namespaces) == 0 {
			warnings = append(warnings,
				"enableRackIDOverride is set but rackConfig.namespaces is empty. "+
					"Consider specifying namespaces for namespace rack-aware setup.",
			)
		}
	}

	// Validate namespace names
	// TODO: Add more validation for namespace name
	for _, nsName := range cluster.Spec.RackConfig.Namespaces {
		if strings.Contains(nsName, " ") {
			return warnings, fmt.Errorf(
				"namespace name `%s` cannot have spaces, Namespaces %v", nsName,
				cluster.Spec.RackConfig.Namespaces,
			)
		}
	}

	rackMap := map[int]bool{}
	migrateFillDelaySet := sets.Set[uint32]{}
	advertiseIPv6Set := sets.Set[bool]{}
	enforceFIPSSet := sets.Set[bool]{}

	var racksBlockedFromRoster int

	for idx := range cluster.Spec.RackConfig.Racks {
		rack := &cluster.Spec.RackConfig.Racks[idx]
		// Check for duplicate
		if _, ok := rackMap[rack.ID]; ok {
			return warnings, fmt.Errorf(
				"duplicate rackID %d not allowed, racks %v", rack.ID,
				cluster.Spec.RackConfig.Racks,
			)
		}

		rackMap[rack.ID] = true

		// Validate revision character set. A revision with invalid characters
		// (uppercase, dot, underscore, trailing hyphen) is embedded directly into
		// the StatefulSet name and would silently corrupt DNS resolution or cause
		// the StatefulSet to fail at creation time.
		if rack.Revision != "" {
			if errs := k8svalidation.IsDNS1123Label(rack.Revision); len(errs) > 0 {
				return warnings, fmt.Errorf(
					"rack revision %q for rack ID %d is invalid: %s",
					rack.Revision, rack.ID, strings.Join(errs, "; "))
			}
		}

		if rack.InputAerospikeConfig != nil {
			_, inputRackNetwork := rack.InputAerospikeConfig.Value["network"]
			_, inputRackSecurity := rack.InputAerospikeConfig.Value["security"]

			if inputRackNetwork || inputRackSecurity {
				// Aerospike K8s Operator doesn't support different network configurations for different racks.
				// I.e.
				//    - the same heartbeat port (taken from current node) is used for all peers regardless to racks.
				//    - a single target port is used in headless service and LB.
				//    - we need to refactor how connection is created to AS to take into account rack's network config.
				// So, just reject rack specific network connections for now.
				return warnings, fmt.Errorf(
					"you can't specify network or security configuration for rack %d ("+
						"network and security should be the same for all racks)",
					rack.ID,
				)
			}
		}

		// Storage should be validated before validating aerospikeConfig and fileStorage
		warns, err := validateStorage(&rack.Storage, &cluster.Spec.PodSpec)
		warnings = append(warnings, warns...)

		if err != nil {
			return warnings, err
		}

		// Validate common aerospike config schema and fields
		var configWarns admission.Warnings

		configWarns, err = validateAerospikeConfig(aslog, version, schema,
			&rack.AerospikeConfig, &rack.Storage, int(cluster.Spec.Size),
			cluster.Spec.OperatorClientCertSpec,
		)
		warnings = append(warnings, configWarns...)

		if err != nil {
			return warnings, err
		}

		err = validateRequiredFileStorageForMetadata(
			rack.AerospikeConfig, &rack.Storage, cluster.Spec.ValidationPolicy,
		)
		if err != nil {
			return warnings, err
		}

		err = validateRequiredFileStorageForAerospikeConfig(
			rack.AerospikeConfig, &rack.Storage,
		)
		if err != nil {
			return warnings, err
		}

		migrateFillDelay, err := asdbv1.GetMigrateFillDelay(&rack.AerospikeConfig)
		if err != nil {
			return warnings, err
		}

		migrateFillDelaySet.Insert(uint32(migrateFillDelay)) //nolint:gosec // migrate-fill-delay is bounded by uint32 range

		advertiseIPv6Set.Insert(asdbv1.GetAdvertiseIPv6(&rack.AerospikeConfig))

		// An unset enforce-fips counts as false.
		serviceConf, _ := rack.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
		enforceFIPS, _ := serviceConf[asdbv1.ConfKeyEnforceFIPS].(bool)
		enforceFIPSSet.Insert(enforceFIPS)

		if asdbv1.GetBool(rack.ForceBlockFromRoster) {
			racksBlockedFromRoster++
		}
	}

	if err := validateRackBlockedFromRoster(racksBlockedFromRoster, cluster); err != nil {
		return warnings, err
	}

	// If len of migrateFillDelaySet is more than 1, it means that different migrate-fill-delay is set across racks
	if migrateFillDelaySet.Len() > 1 {
		return warnings, fmt.Errorf("migrate-fill-delay value should be same across all racks")
	}

	// A mixed value would advertise IPv6 from some nodes only, leaving IPv6 clients a partial cluster.
	if advertiseIPv6Set.Len() > 1 {
		return warnings, fmt.Errorf("advertise-ipv6 value should be same across all racks")
	}

	if enforceFIPSSet.Len() > 1 {
		return warnings, fmt.Errorf("%s value should be same across all racks", asdbv1.ConfKeyEnforceFIPS)
	}

	// Validate batch upgrade/restart param
	if err := validateBatchSize(
		cluster.Spec.RackConfig.RollingUpdateBatchSize, "spec.rackConfig.rollingUpdateBatchSize", true, cluster,
	); err != nil {
		return warnings, err
	}

	// Validate batch scaleDown param
	if err := validateBatchSize(
		cluster.Spec.RackConfig.ScaleDownBatchSize, "spec.rackConfig.scaleDownBatchSize", false, cluster,
	); err != nil {
		return warnings, err
	}

	if err := validateRevisionUpdateBatchSize(cluster); err != nil {
		return warnings, err
	}

	// Validate MaxIgnorablePods param
	if cluster.Spec.RackConfig.MaxIgnorablePods != nil {
		if err := validateIntOrStringField(cluster.Spec.RackConfig.MaxIgnorablePods,
			"spec.rackConfig.maxIgnorablePods"); err != nil {
			return warnings, err
		}
	}

	if err := validateReplicationFactorConsistencyAcrossRacks(cluster.Spec.RackConfig.Racks); err != nil {
		return warnings, err
	}

	// TODO: should not use batch if racks are less than replication-factor
	return warnings, nil
}

func validateRackBlockedFromRoster(racksBlockedFromRoster int, cluster *asdbv1.AerospikeCluster) error {
	if racksBlockedFromRoster > 0 {
		if cluster.Spec.RackConfig.MaxIgnorablePods != nil {
			return fmt.Errorf("forceBlockFromRoster cannot be used together with maxIgnorablePods")
		}

		if len(cluster.Spec.RosterNodeBlockList) > 0 {
			return fmt.Errorf("forceBlockFromRoster cannot be used together with RosterNodeBlockList")
		}

		remainingRacks := len(cluster.Spec.RackConfig.Racks) - racksBlockedFromRoster
		if err := validateRackCountConstraints(remainingRacks, &cluster.Spec.RackConfig); err != nil {
			return err
		}
	}

	return nil
}

func validateRackCountConstraints(remainingRacks int, rackConfig *asdbv1.RackConfig) error {
	if remainingRacks <= 0 {
		return fmt.Errorf("all racks cannot have forceBlockFromRoster enabled. At least one rack must remain in the roster")
	}

	if remainingRacks == 1 && (rackConfig.RollingUpdateBatchSize != nil || rackConfig.ScaleDownBatchSize != nil ||
		rackConfig.HasRevisionUpdateBatchSize()) {
		return fmt.Errorf("with only one rack in roster, cannot use rollingUpdateBatchSize or scaleDownBatchSize " +
			"or revisionUpdateStrategy.batchSize")
	}

	return nil
}

type nsConf struct {
	noOfRacksForNamespaces int
	replicationFactor      int
	scEnabled              bool
}

func getNsConfForNamespaces(rackConfig *asdbv1.RackConfig) map[string]nsConf {
	nsConfs := map[string]nsConf{}

	for idx := range rackConfig.Racks {
		rack := &rackConfig.Racks[idx]
		nsList := rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})

		for _, nsInterface := range nsList {
			nsName := nsInterface.(map[string]interface{})[asdbv1.ConfKeyName].(string)

			var noOfRacksForNamespaces int
			if _, ok := nsConfs[nsName]; !ok {
				noOfRacksForNamespaces = 1
			} else {
				noOfRacksForNamespaces = nsConfs[nsName].noOfRacksForNamespaces + 1
			}

			rf, _ := validation.GetNamespaceReplicationFactor(nsInterface.(map[string]interface{}))

			ns := nsInterface.(map[string]interface{})
			scEnabled := asdbv1.IsNSSCEnabled(ns)
			nsConfs[nsName] = nsConf{
				noOfRacksForNamespaces: noOfRacksForNamespaces,
				replicationFactor:      rf,
				scEnabled:              scEnabled,
			}
		}
	}

	return nsConfs
}

// getAllNamespaceNamesAndRFMap collects all unique namespace identifiers ("name@rackID") and
// their replication factors from every rack in the spec.
// Keys use the "name@rackID" format so that the same namespace name in different racks is
// tracked independently (enabling per-rack addition/removal detection).
func getAllNamespaceNamesAndRFMap(spec *asdbv1.AerospikeClusterSpec) (allNsNames sets.Set[string],
	nsRFMap map[string]int) {
	allNsNames = make(sets.Set[string])
	nsRFMap = make(map[string]int)

	for idx := range spec.RackConfig.Racks {
		rack := &spec.RackConfig.Racks[idx]

		nsList, ok := rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
		if !ok {
			continue
		}

		for _, nsInterface := range nsList {
			ns, ok := nsInterface.(map[string]interface{})
			if !ok {
				continue
			}

			name, ok := ns[asdbv1.ConfKeyName].(string)
			if !ok {
				continue
			}

			key := name + "@" + strconv.Itoa(rack.ID)
			allNsNames.Insert(key)

			rf, err := validation.GetNamespaceReplicationFactor(ns)
			if err != nil {
				rf = 2 // use Aerospike default when not explicitly set
			}

			nsRFMap[key] = rf
		}
	}

	return allNsNames, nsRFMap
}

// ******************************************************************************
// Helper
// ******************************************************************************

// minRevisionReservation is the minimum number of revision characters reserved
// in the projected label-rune formula on CREATE when no (or a short) revision is given.
// A cluster whose name passes the projected-name check with this reservation is
// guaranteed to remain valid for any future revision up to this many characters,
// without requiring re-validation on UPDATE.
const minRevisionReservation = 3

// k8sControllerRevisionHashLabelValueMaxRunes is a conservative maximum length of
// the value of statefulset.kubernetes.io/controller-revision-hash on a Pod
// (hex; current Kubernetes uses at most 10 for this value).
const k8sControllerRevisionHashLabelValueMaxRunes = 10

// cgroupMemTrackingWarning returns a warning when aerospikeConfig.service.cgroup-mem-tracking
// is absent or not true for a version that requires it. An empty slice means no warning.
func cgroupMemTrackingWarning(version string, conf map[string]interface{}) admission.Warnings {
	cmp, err := lib.CompareVersions(version, minVersionForCgroupMemTracking)
	if err != nil || cmp < 0 {
		return nil
	}

	serviceConf, ok := conf[asdbv1.ConfKeyService].(map[string]interface{})
	if !ok {
		return nil
	}

	val, exists := serviceConf[asdbv1.ConfigKeyCgroupMemTracking]
	enabled, _ := val.(bool)

	if !exists || !enabled {
		return admission.Warnings{fmt.Sprintf(
			"aerospikeConfig.service.cgroup-mem-tracking is not set to true for Aerospike server version %s or later",
			minVersionForCgroupMemTracking,
		)}
	}

	return nil
}

// validateUnknownPreviewFeature handles a spec.previewFeatures name that is not in
// asdbv1.PreviewFeatureVersions, on a cluster that runs the server version; schema is how
// that version's config is checked. The name is admitted, with the returned warning, only
// when the version runs without a config schema. A cluster whose config is validated,
// against the version's own schema or a fallback one, gets no relaxation, so an unknown
// name is rejected.
func validateUnknownPreviewFeature(
	name, version string, schema configschema.SchemaResolution,
) (warning string, err error) {
	if schema.Skip {
		return fmt.Sprintf(
			"preview feature %q is not known to this operator; passing it to the server unchecked because "+
				"server version %s has no config schema and %s is enabled",
			name, version, asdbv1.AllowUnvalidatedVersionsEnvVar,
		), nil
	}

	knownNames := slices.Sorted(maps.Keys(asdbv1.PreviewFeatureVersions))

	if schema.FellBack {
		return "", fmt.Errorf(
			"unknown preview feature %q; known features: %v. Server version %s is validated against the "+
				"%s schema by the config schema fallback. To pass a preview feature the operator does not "+
				"know, turn %s off and set %s=true on the operator",
			name, knownNames, version, schema.SchemaVersion,
			configschema.FallbackField, asdbv1.AllowUnvalidatedVersionsEnvVar,
		)
	}

	return "", fmt.Errorf("unknown preview feature %q; known features: %v", name, knownNames)
}

// isPreviewFeatureGA reports whether a known preview feature has graduated to GA in the given
// server version. A feature still in preview (no GAVersion) is never GA.
func isPreviewFeatureGA(name, version string) (bool, error) {
	gaVersion := asdbv1.PreviewFeatureVersions[name].GAVersion
	if gaVersion == "" {
		return false, nil
	}

	val, err := lib.CompareVersions(version, gaVersion)
	if err != nil {
		return false, fmt.Errorf(
			"failed to check image version against GA version for preview feature %q: %v", name, err,
		)
	}

	return val >= 0, nil
}

// validatePreviewFeatures validates spec.previewFeatures: rejects unknown names unless the
// operator runs the version unvalidated, checks server version compatibility, rejects a
// feature that has graduated to GA, and cross-checks with aerospikeConfig fields that
// require opt-in.
func validatePreviewFeatures(
	cluster *asdbv1.AerospikeCluster, version string, schema configschema.SchemaResolution,
) (admission.Warnings, error) {
	var warnings admission.Warnings

	for _, name := range cluster.Spec.PreviewFeatures {
		info, known := asdbv1.PreviewFeatureVersions[name]
		if !known {
			warning, err := validateUnknownPreviewFeature(name, version, schema)
			if err != nil {
				return warnings, err
			}

			warnings = append(warnings, warning)

			continue
		}

		val, err := lib.CompareVersions(version, info.MinVersion)
		if err != nil {
			return warnings, fmt.Errorf("failed to check image version for preview feature %q: %v", name, err)
		}

		if val < 0 {
			return warnings, fmt.Errorf(
				"preview feature %q requires server version >= %s, but image version is %s",
				name, info.MinVersion, version,
			)
		}

		// Same as the server: a graduated name is not a --preview value any more, and asd refuses to start with it.
		isGA, err := isPreviewFeatureGA(name, version)
		if err != nil {
			return warnings, err
		}

		if isGA {
			return warnings, fmt.Errorf(
				"%q is not a preview feature in server version %s: it graduated to GA in %s; "+
					"remove it from spec.previewFeatures",
				name, version, info.GAVersion,
			)
		}
	}

	// The loop above only sees names that are listed. This handles the opposite case, where
	// index-checkpoint is not listed: while it is a preview feature (8.2.0.x) its config keys
	// need the opt-in, so they are rejected. From GA the keys need no opt-in, so the check is
	// skipped.
	checkpointGA, err := isPreviewFeatureGA(asdbv1.PreviewFeatureIndexCheckpoint, version)
	if err != nil {
		return warnings, err
	}

	checkpointEnabled := asdbv1.IsPreviewFeatureEnabled(
		cluster.Spec.PreviewFeatures, asdbv1.PreviewFeatureIndexCheckpoint,
	)

	if !checkpointGA && !checkpointEnabled {
		for idx := range cluster.Spec.RackConfig.Racks {
			rack := &cluster.Spec.RackConfig.Racks[idx]

			if err := validateNoIndexCheckpointKeys(rack.AerospikeConfig.Value); err != nil {
				return warnings, err
			}
		}
	}

	// backup-restore has no GA version yet, so its keys always need the opt-in.
	if !asdbv1.IsPreviewFeatureEnabled(cluster.Spec.PreviewFeatures, asdbv1.PreviewFeatureBackupRestore) {
		for idx := range cluster.Spec.RackConfig.Racks {
			rack := &cluster.Spec.RackConfig.Racks[idx]

			if err := validateNoBackupRestoreKeys(rack.AerospikeConfig.Value); err != nil {
				return warnings, err
			}
		}
	}

	return warnings, nil
}

// backupRestoreServiceKeys are the service-context keys the server accepts only with --preview backup-restore.
var backupRestoreServiceKeys = []string{
	asdbv1.ConfKeyServiceMaxBackupThreads,
	asdbv1.ConfKeyServiceMaxRestoreThreads,
}

// validateNoBackupRestoreKeys rejects any backup-restore config key when "backup-restore" is absent
// from spec.previewFeatures: the server refuses to start with them.
func validateNoBackupRestoreKeys(config map[string]interface{}) error {
	serviceConf, ok := config[asdbv1.ConfKeyService].(map[string]interface{})
	if !ok {
		return nil
	}

	for _, key := range backupRestoreServiceKeys {
		if _, has := serviceConf[key]; has {
			return fmt.Errorf(
				"aerospikeConfig.service has %s configured but %q is not listed in spec.previewFeatures",
				key, asdbv1.PreviewFeatureBackupRestore,
			)
		}
	}

	return nil
}

// indexCheckpointNamespaceKeys are the namespace-context keys the server gates behind
// --preview index-checkpoint until the feature is GA. The path itself is service-context and
// checked separately.
var indexCheckpointNamespaceKeys = []string{
	asdbv1.ConfKeyIndexCheckpointThreads,
	asdbv1.ConfKeyIndexCheckpointCompression,
	asdbv1.ConfKeySkipCheckpoint,
}

// validateNoIndexCheckpointKeys rejects any index-checkpoint config key when
// "index-checkpoint" is absent from spec.previewFeatures. All four are gated, not just the path.
// Only applies to server versions where index-checkpoint is still a preview feature.
func validateNoIndexCheckpointKeys(config map[string]interface{}) error {
	if serviceConf, ok := config[asdbv1.ConfKeyService].(map[string]interface{}); ok {
		if _, has := serviceConf[asdbv1.ConfKeyServiceIndexCheckpointPath]; has {
			return fmt.Errorf(
				"aerospikeConfig.service has %s configured but %q is not listed in spec.previewFeatures",
				asdbv1.ConfKeyServiceIndexCheckpointPath, asdbv1.PreviewFeatureIndexCheckpoint,
			)
		}
	}

	nsList, ok := config[asdbv1.ConfKeyNamespace].([]interface{})
	if !ok {
		return nil
	}

	for _, nsIface := range nsList {
		nsConf, ok := nsIface.(map[string]interface{})
		if !ok {
			continue
		}

		for _, key := range indexCheckpointNamespaceKeys {
			if _, has := nsConf[key]; has {
				return fmt.Errorf(
					"namespace %v has %s configured but %q is not listed in spec.previewFeatures",
					nsConf[asdbv1.ConfKeyName], key, asdbv1.PreviewFeatureIndexCheckpoint,
				)
			}
		}
	}

	return nil
}

// allowUnsafeLuaMinByBaseVersion maps a config-schema version to the first server
// build on that schema that accepts mod-lua.allow-unsafe-lua. Support arrived in a
// patch, and asconfig selects a schema by major.minor.patch, so the field is in the
// schema for every build. These floors reject builds that predate the backport.
//
// Introduced in 8.1.2.2 and backported to 8.0.0.17, 7.2.0.19, and 7.1.0.25.
// 8.1.0 and 8.1.1 never received it; their schemas omit the field.
// 8.2.0 and later include it with no build floor. KO-650.
var allowUnsafeLuaMinByBaseVersion = map[string]string{
	"7.1.0": "7.1.0.25",
	"7.2.0": "7.2.0.19",
	"8.0.0": "8.0.0.17",
	"8.1.2": "8.1.2.2",
}

// validateTLS13Version rejects TLSv1.3 in protocols on a server older than minVersionForTLS13, which refuses
// to start with it.
func validateTLS13Version(version string, config map[string]interface{}) error {
	if cmp, err := lib.CompareVersions(version, minVersionForTLS13); err != nil || cmp >= 0 {
		return nil
	}

	for name, protocols := range validation.GetTLSProtocols(config) {
		if strings.Contains(strings.ToLower(protocols), "tlsv1.3") {
			return fmt.Errorf("tls %q: protocols %q: TLSv1.3 requires Aerospike Server >= %s, and image "+
				"version %s refuses to start with it", name, protocols, minVersionForTLS13, version)
		}
	}

	return nil
}

// validateAllowUnsafeLua rejects mod-lua.allow-unsafe-lua on server builds that do not
// recognize the config. The key is rejected whenever it is set, including an explicit
// false, because an older server fails at startup on an unknown config name.
func validateAllowUnsafeLua(version string, config map[string]interface{}) error {
	if config == nil {
		return nil
	}

	modLua, ok := config[asdbv1.ConfKeyModLua].(map[string]interface{})
	if !ok {
		return nil
	}

	if _, exists := modLua[asdbv1.ConfKeyAllowUnsafeLua]; !exists {
		return nil
	}

	base, err := asconfig.BaseVersion(version)
	if err != nil {
		return fmt.Errorf("check allow-unsafe-lua support for image version %s: %w", version, err)
	}

	minVersion, ok := allowUnsafeLuaMinByBaseVersion[base]
	if !ok {
		return nil
	}

	cmp, err := lib.CompareVersions(version, minVersion)
	if err != nil {
		return fmt.Errorf("check allow-unsafe-lua support for image version %s: %w", version, err)
	}

	if cmp < 0 {
		return fmt.Errorf(
			"allow-unsafe-lua requires Aerospike Server >= %s; image version %s does not support it",
			minVersion, version,
		)
	}

	return nil
}

// validateAerospikeConfig validates a rack's aerospikeConfig. version is the server
// image version; schema says which config schema validates it, if any.
func validateAerospikeConfig(
	aslog logr.Logger, version string, schema configschema.SchemaResolution, configSpec *asdbv1.AerospikeConfigSpec,
	storage *asdbv1.AerospikeStorageSpec, clSize int,
	clientCert *asdbv1.AerospikeOperatorClientCertSpec,
) (admission.Warnings, error) {
	// On schema lines where allow-unsafe-lua arrived in a patch, reject builds
	// older than that line's backport. Other versions are left to schema validation.
	if err := validateAllowUnsafeLua(version, configSpec.Value); err != nil {
		return nil, err
	}

	// It validates the aerospikeConfig schema, unless the version runs without one, and
	// generic aerospikeConfig fields
	if schema.Skip {
		if err := validation.ValidateAerospikeConfigWithoutSchema(configSpec.Value, clSize); err != nil {
			return nil, err
		}
	} else if err := validation.ValidateAerospikeConfig(
		aslog, schema.SchemaVersion, configSpec.Value, clSize,
	); err != nil {
		return nil, err
	}

	if err := validateNetworkConfig(version, configSpec.Value, clientCert); err != nil {
		return nil, err
	}

	if err := validateNamespaceConfig(configSpec.Value, storage); err != nil {
		return nil, err
	}

	if err := validateIndexCheckpointConfig(configSpec.Value, storage); err != nil {
		return nil, err
	}

	return cgroupMemTrackingWarning(version, configSpec.Value), nil
}

func validateNetworkConfig(version string, config map[string]interface{},
	operatorClientCert *asdbv1.AerospikeOperatorClientCertSpec,
) error {
	if err := validateTLS13Version(version, config); err != nil {
		return err
	}

	// network conf
	networkConf := config["network"].(map[string]interface{})
	serviceConf := networkConf[asdbv1.ConfKeyNetworkService]

	return validateTLSClientNames(
		serviceConf.(map[string]interface{}), operatorClientCert,
	)
}

func validateTLSClientNames(
	serviceConf map[string]interface{},
	clientCertSpec *asdbv1.AerospikeOperatorClientCertSpec,
) error {
	dnsNames, err := validation.ValidateTLSAuthenticateClient(serviceConf)
	if err != nil {
		return err
	}

	if len(dnsNames) == 0 {
		return nil
	}

	localCertNames, err := readNamesFromLocalCertificate(clientCertSpec)
	if err != nil {
		return err
	}

	if !containsAnyName(dnsNames, localCertNames) && len(localCertNames) > 0 {
		return fmt.Errorf(
			"tls-authenticate-client (%+v) doesn't contain name from Operator's certificate (%+v), "+
				"configure OperatorClientCertSpec.TLSClientName properly",
			dnsNames, localCertNames,
		)
	}

	return nil
}

func containsAnyName(
	clientNames []string, namesToFind map[string]struct{},
) bool {
	for _, clientName := range clientNames {
		if _, exists := namesToFind[clientName]; exists {
			return true
		}
	}

	return false
}

func readNamesFromLocalCertificate(clientCertSpec *asdbv1.AerospikeOperatorClientCertSpec) (
	map[string]struct{}, error,
) {
	result := make(map[string]struct{})
	if clientCertSpec == nil || clientCertSpec.CertPathInOperator == nil ||
		clientCertSpec.CertPathInOperator.ClientCertPath == "" {
		return result, nil
	}

	r, err := os.ReadFile(clientCertSpec.CertPathInOperator.ClientCertPath)
	if err != nil {
		return result, err
	}

	block, _ := pem.Decode(r)

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return result, err
	}

	if cert.Subject.CommonName != "" {
		result[cert.Subject.CommonName] = struct{}{}
	}

	for _, dns := range cert.DNSNames {
		result[dns] = struct{}{}
	}

	return result, nil
}

// validateNamespaceConfig validates namespace config based on storage config
// It validates namespace storage-engine devices and files against storage config
// It validates namespace index-type and sindex-type mounts against storage config
// It does not do any basic aerospikeConfig related validation like format, required fields etc. as it is already done
// as part of ValidateAerospikeConfig
func validateNamespaceConfig(
	config map[string]interface{}, storage *asdbv1.AerospikeStorageSpec,
) error {
	nsConfInterfaceList := config[asdbv1.ConfKeyNamespace].([]interface{})

	// Get list of all devices used in namespace. match it with namespace device list
	blockStorageDeviceList, fileStorageList, err := getAerospikeStorageList(storage, true)
	if err != nil {
		return err
	}

	for _, nsConfInterface := range nsConfInterfaceList {
		// Validate new namespace conf
		nsConf := nsConfInterface.(map[string]interface{})

		if nsStorage, ok := nsConf["storage-engine"]; ok {
			if !validation.IsInMemoryNamespace(nsConf) && !validation.IsDeviceOrPmemNamespace(nsConf) {
				return fmt.Errorf(
					"storage-engine not supported for namespace %v", nsConf,
				)
			}

			if devices, ok := nsStorage.(map[string]interface{})["devices"]; ok {
				deviceSlice, ok := devices.([]interface{})
				if !ok {
					return fmt.Errorf(
						"namespace storage devices must be a list, got %T", devices,
					)
				}

				for _, device := range deviceSlice {
					dev, ok := device.(string)
					if !ok {
						return fmt.Errorf(
							"namespace storage device must be a string, got %T", device,
						)
					}

					dev = strings.TrimSpace(dev)

					dList := strings.Fields(dev)
					for _, d := range dList {
						// Namespace device should be present in BlockStorage config section
						if !utils.ContainsString(blockStorageDeviceList, d) {
							if utils.ContainsString(fileStorageList, d) {
								return fmt.Errorf(
									"namespace storage device %v is configured as a Filesystem-mode volume; "+
										"storage-engine devices require a Block-mode PersistentVolume",
									d,
								)
							}

							return fmt.Errorf(
								"namespace storage device related devicePath %v not found in Storage config %v",
								d, storage,
							)
						}
					}
				}
			}

			if files, ok := nsStorage.(map[string]interface{})["files"]; ok {
				fileSlice, ok := files.([]interface{})
				if !ok {
					return fmt.Errorf(
						"namespace storage files must be a list, got %T", files,
					)
				}

				for _, file := range fileSlice {
					f, ok := file.(string)
					if !ok {
						return fmt.Errorf(
							"namespace storage file must be a string, got %T", file,
						)
					}

					f = strings.TrimSpace(f)

					fList := strings.Fields(f)
					for _, fp := range fList {
						dirPath := filepath.Dir(fp)
						if !isFileStorageConfiguredForDir(
							fileStorageList, dirPath,
						) {
							return fmt.Errorf(
								"namespace storage file related mountPath %v not found in storage config %v",
								dirPath, storage,
							)
						}
					}
				}
			}
		} else {
			return fmt.Errorf("storage-engine config is required for namespace")
		}
	}

	// Validate index-type and sindex-type
	for _, nsConfInterface := range nsConfInterfaceList {
		nsConf := nsConfInterface.(map[string]interface{})

		for _, indexKey := range validation.IndexTypeKeys {
			if validation.IsShMemIndexType(nsConf, indexKey) {
				continue
			}

			if nsIndexStorage, ok := nsConf[indexKey]; ok {
				if mounts, ok := nsIndexStorage.(map[string]interface{})[asdbv1.ConfKeyMounts]; ok {
					for _, mount := range mounts.([]interface{}) {
						// Namespace index/sindex mount should be present in filesystem config section
						if !utils.ContainsString(fileStorageList, mount.(string)) {
							return fmt.Errorf(
								"namespace %s mount %v not found in Storage config %v",
								indexKey, mount, storage,
							)
						}
					}
				}
			}
		}
	}

	return nil
}

// validateIndexCheckpointConfig validates the cluster-wide index checkpoint config.
func validateIndexCheckpointConfig(
	config map[string]interface{}, storage *asdbv1.AerospikeStorageSpec,
) error {
	cpPath := asdbv1.GetIndexCheckpointPath(config)
	if cpPath == "" {
		return nil
	}

	if err := validateIndexCheckpointVolume(storage, cpPath); err != nil {
		return err
	}

	// Every namespace must follow the server namespace name check once the global index-checkpoint-path is enabled.
	// This ensures the namespace name doesn't conflict with go-live cleanup by asd at startup
	for _, name := range asdbv1.GetNamespaceNamesFromConfig(config) {
		if !asdbv1.IsCheckpointUsableNamespaceName(name) {
			return fmt.Errorf(
				"namespace %q has a name unusable with service index-checkpoint-path: it must not "+
					"be \".\" or \"..\", contain \"/\", or end in \".tmp\" or \".deleting\". "+
					"Rename the namespace, or unset index-checkpoint-path", name,
			)
		}
	}

	return nil
}

// validateIndexCheckpointVolume validates that the volume backing
// aerospikeConfig.service.index-checkpoint-path is a durable, PersistentVolumeClaim-backed filesystem volume.
func validateIndexCheckpointVolume(
	storage *asdbv1.AerospikeStorageSpec, cpPath string,
) error {
	volume := asdbv1.GetVolumeForAerospikePath(storage, cpPath)
	if volume == nil {
		return fmt.Errorf(
			"service index-checkpoint-path %q is not backed by any storage volume in spec.storage", cpPath,
		)
	}

	if volume.Source.PersistentVolume == nil {
		return fmt.Errorf(
			"service index-checkpoint-path %q is backed by volume %q whose source is not a "+
				"persistentVolumeClaim; index-checkpoint-path requires a Filesystem-mode PersistentVolume",
			cpPath, volume.Name,
		)
	}

	if volume.Source.PersistentVolume.VolumeMode != v1.PersistentVolumeFilesystem {
		return fmt.Errorf(
			"service index-checkpoint-path %q is backed by volume %q with volumeMode %s; "+
				"index-checkpoint-path requires a Filesystem-mode PersistentVolume",
			cpPath, volume.Name, volume.Source.PersistentVolume.VolumeMode,
		)
	}

	return nil
}

func validateAerospikeConfigUpdate(
	aslog logr.Logger,
	incomingSpec, outgoingSpec, currentStatus *asdbv1.AerospikeConfigSpec,
) error {
	aslog.Info("Validate AerospikeConfig update")

	newConf := incomingSpec.Value
	oldConf := outgoingSpec.Value

	if err := validation.ValidateAerospikeConfigUpdateWithoutSchema(oldConf, newConf); err != nil {
		return err
	}

	if err := validateTLSProtocolsUpdate(incomingSpec, outgoingSpec, currentStatus); err != nil {
		return err
	}

	return validateNsConfUpdateFromStatus(incomingSpec, currentStatus)
}

// validateTLSProtocolsUpdate rejects a protocols change that shares no TLS version with a value nodes may still
// run: the old spec value, or the last applied one while a rolling restart is in progress. Nodes on the two
// values couldn't connect. Going back to the last applied value is allowed, so a split cluster can be
// recovered, and a cluster that never completed a reconcile isn't checked.
func validateTLSProtocolsUpdate(incomingSpec, outgoingSpec, currentStatus *asdbv1.AerospikeConfigSpec) error {
	if currentStatus == nil {
		return nil
	}

	appliedValues := validation.GetTLSProtocols(currentStatus.Value)
	oldValues := validation.GetTLSProtocols(outgoingSpec.Value)

	for name, newValue := range validation.GetTLSProtocols(incomingSpec.Value) {
		oldValue, exists := oldValues[name]
		if !exists || newValue == oldValue {
			continue
		}

		running := []string{oldValue}

		if appliedValue, applied := appliedValues[name]; applied {
			if newValue == appliedValue {
				continue
			}

			running = append(running, appliedValue)
		}

		for _, value := range running {
			if !validation.ShareTLSVersion(value, newValue) {
				return fmt.Errorf("tls %q: protocols %q and %q share no TLS version, so nodes on %q couldn't "+
					"connect to restarted nodes during the rolling restart. Change it in two steps, through a "+
					"value that accepts both, e.g. %q, and let each rolling restart finish", name, value, newValue,
					value, validation.TLSProtocolsTwoStepExample)
			}
		}
	}

	return nil
}

func validateNetworkPolicyUpdate(oldPolicy, newPolicy *asdbv1.AerospikeNetworkPolicy) error {
	if oldPolicy.FabricType != newPolicy.FabricType {
		return fmt.Errorf("cannot update fabric type")
	}

	if oldPolicy.TLSFabricType != newPolicy.TLSFabricType {
		return fmt.Errorf("cannot update tlsFabric type")
	}

	if newPolicy.FabricType == asdbv1.AerospikeNetworkTypeCustomInterface &&
		!reflect.DeepEqual(oldPolicy.CustomFabricNetworkNames, newPolicy.CustomFabricNetworkNames) {
		return fmt.Errorf("cannot change/update customFabricNetworkNames")
	}

	if newPolicy.TLSFabricType == asdbv1.AerospikeNetworkTypeCustomInterface &&
		!reflect.DeepEqual(oldPolicy.CustomTLSFabricNetworkNames, newPolicy.CustomTLSFabricNetworkNames) {
		return fmt.Errorf("cannot change/update customTLSFabricNetworkNames")
	}

	return nil
}

func validateNsConfUpdateFromStatus(newConfSpec, currentStatus *asdbv1.AerospikeConfigSpec) error {
	var statusNsConfList []interface{}

	if currentStatus != nil && len(currentStatus.Value) != 0 {
		statusConf := currentStatus.Value
		statusNsConfList = statusConf[asdbv1.ConfKeyNamespace].([]interface{})
	}

	newConf := newConfSpec.Value
	newNsConfList := newConf[asdbv1.ConfKeyNamespace].([]interface{})

	return validateStorageEngineDeviceListUpdate(newNsConfList, statusNsConfList)
}

func validateStorageEngineDeviceListUpdate(nsConfList, statusNsConfList []interface{}) error {
	deviceList, fileList, err := validation.ValidateStorageEngineDeviceList(nsConfList)
	if err != nil {
		return err
	}

	for _, statusNsConfInterface := range statusNsConfList {
		nsConf := statusNsConfInterface.(map[string]interface{})
		namespace := nsConf[asdbv1.ConfKeyName].(string)
		storage := nsConf[asdbv1.ConfKeyStorageEngine].(map[string]interface{})

		if devices, ok := storage["devices"]; ok {
			deviceSlice, ok := devices.([]interface{})
			if !ok {
				return fmt.Errorf(
					"namespace %s storage devices must be a list, got %T", namespace, devices,
				)
			}

			for _, d := range deviceSlice {
				device, ok := d.(string)
				if !ok {
					return fmt.Errorf(
						"namespace %s storage device must be a string, got %T", namespace, d,
					)
				}

				if deviceList[device] != "" && deviceList[device] != namespace {
					return fmt.Errorf(
						"device %s can not be removed and re-used in a different namespace at the same time. "+
							"It has to be removed first. currentNamespace `%s`, oldNamespace `%s`",
						device, deviceList[device], namespace,
					)
				}
			}
		}

		if files, ok := storage["files"]; ok {
			fileSlice, ok := files.([]interface{})
			if !ok {
				return fmt.Errorf(
					"namespace %s storage files must be a list, got %T", namespace, files,
				)
			}

			for _, d := range fileSlice {
				file, ok := d.(string)
				if !ok {
					return fmt.Errorf(
						"namespace %s storage file must be a string, got %T", namespace, d,
					)
				}

				if fileList[file] != "" && fileList[file] != namespace {
					return fmt.Errorf(
						"file %s can not be removed and re-used in a different namespace at the same time. "+
							"It has to be removed first. currentNamespace `%s`, oldNamespace `%s`",
						file, fileList[file], namespace,
					)
				}
			}
		}
	}

	return nil
}

func validateWorkDir(workDirPath string, fileStorageList []string) error {
	if !filepath.IsAbs(workDirPath) {
		return fmt.Errorf(
			"aerospike work directory path %s must be absolute",
			workDirPath,
		)
	}

	if !isFileStorageConfiguredForDir(fileStorageList, workDirPath) {
		return fmt.Errorf(
			"aerospike work directory path %s not found in storage volume's aerospike paths %v",
			workDirPath, fileStorageList,
		)
	}

	return nil
}

func validateRequiredFileStorageForMetadata(
	configSpec asdbv1.AerospikeConfigSpec, storage *asdbv1.AerospikeStorageSpec,
	validationPolicy *asdbv1.ValidationPolicySpec,
) error {
	_, onlyPVFileStorageList, err := getAerospikeStorageList(storage, true)
	if err != nil {
		return err
	}

	// Validate work directory.
	if !validationPolicy.SkipWorkDirValidate {
		workDirPath := asdbv1.GetWorkDirectory(configSpec)

		if err := validateWorkDir(workDirPath, onlyPVFileStorageList); err != nil {
			return err
		}
	} else {
		workDirPath := asdbv1.GetConfiguredWorkDirectory(configSpec)

		if workDirPath != "" {
			_, allFileStorageList, err := getAerospikeStorageList(storage, false)
			if err != nil {
				return err
			}

			if err := validateWorkDir(workDirPath, allFileStorageList); err != nil {
				return err
			}
		}
	}

	return nil
}

func validateRequiredFileStorageForAerospikeConfig(
	configSpec asdbv1.AerospikeConfigSpec, storage *asdbv1.AerospikeStorageSpec,
) error {
	featureKeyFilePaths := getFeatureKeyFilePaths(configSpec)
	xdrAuthPasswordFilePaths := getXDRAuthPasswordFilePaths(configSpec)
	nonCAPaths, caPaths := getTLSFilePaths(configSpec)
	defaultPassFilePath := asdbv1.GetDefaultPasswordFilePath(&configSpec)

	// TODO: What if default password file is given via Secret Manager?
	// How operator will access that file? Should we allow that?

	var allPaths []string

	for _, path := range featureKeyFilePaths {
		if !isSecretManagerPath(path) {
			allPaths = append(allPaths, path)
		}
	}

	for _, path := range xdrAuthPasswordFilePaths {
		if !isSecretManagerPath(path) {
			allPaths = append(allPaths, path)
		}
	}

	for _, path := range nonCAPaths {
		if !isSecretManagerPath(path) {
			allPaths = append(allPaths, path)
		}
	}

	if defaultPassFilePath != nil {
		if !isSecretManagerPath(*defaultPassFilePath) {
			allPaths = append(allPaths, *defaultPassFilePath)
		} else {
			return fmt.Errorf("default-password-file path doesn't support Secret Manager, path %s", *defaultPassFilePath)
		}
	}

	// CA cert related fields are not supported with Secret Manager, so check their mount volume
	allPaths = append(allPaths, caPaths...)

	for _, path := range allPaths {
		volume := asdbv1.GetVolumeForAerospikePath(storage, filepath.Dir(path))
		if volume == nil {
			return fmt.Errorf(
				"feature-key-file paths or tls paths or default-password-file path or "+
					"xdr.dcs auth-password-file path are not mounted - create an entry for '%s' in 'storage.volumes'",
				path,
			)
		}

		if defaultPassFilePath != nil &&
			(path == *defaultPassFilePath && volume.Source.Secret == nil) {
			return fmt.Errorf(
				"default-password-file path %s volume source should be secret in storage config, volume %v",
				path, volume,
			)
		}
	}

	return nil
}

func validateImage(spec *asdbv1.AerospikeClusterSpec) error {
	if spec.Image == "" {
		return fmt.Errorf("spec.image cannot be empty")
	}

	// Validate image type. Only enterprise and federal image allowed for now.
	if !asdbv1.IsEnterprise(spec.Image) && !asdbv1.IsFederal(spec.Image) {
		return fmt.Errorf("image %q is not supported: only Enterprise and Federal editions are allowed", spec.Image)
	}

	return nil
}

func getFeatureKeyFilePaths(configSpec asdbv1.AerospikeConfigSpec) []string {
	config := configSpec.Value

	// feature-key-file needs secret
	if svc, ok := config[asdbv1.ConfKeyService]; ok {
		if path, ok := svc.(map[string]interface{})["feature-key-file"]; ok {
			return []string{path.(string)}
		} else if pathsInterface, ok := svc.(map[string]interface{})["feature-key-files"]; ok {
			if pathsList, ok := pathsInterface.([]interface{}); ok {
				var paths []string

				for _, pathInt := range pathsList {
					paths = append(paths, pathInt.(string))
				}

				return paths
			}
		}
	}

	// TODO: Assert - this should not happen.
	return nil
}

func getXDRAuthPasswordFilePaths(configSpec asdbv1.AerospikeConfigSpec) []string {
	dcs, err := asdbv1.GetXDRDCs(configSpec)
	if err != nil {
		return nil
	}

	var paths []string

	for _, dcConf := range dcs {
		if path, ok := dcConf[asdbv1.ConfKeyXdrAuthPasswordFile]; ok {
			if pathStr, ok := path.(string); ok && pathStr != "" {
				paths = append(paths, pathStr)
			}
		}
	}

	return paths
}

func getTLSFilePaths(configSpec asdbv1.AerospikeConfigSpec) (nonCAPaths, caPaths []string) {
	config := configSpec.Value

	// feature-key-file needs secret
	if network, ok := config["network"]; ok {
		if tlsListInterface, ok := network.(map[string]interface{})["tls"]; ok {
			if tlsList, ok := tlsListInterface.([]interface{}); ok {
				for _, tlsInterface := range tlsList {
					if path, ok := tlsInterface.(map[string]interface{})["cert-file"]; ok {
						nonCAPaths = append(nonCAPaths, path.(string))
					}

					if path, ok := tlsInterface.(map[string]interface{})["key-file"]; ok {
						nonCAPaths = append(nonCAPaths, path.(string))
					}

					if path, ok := tlsInterface.(map[string]interface{})["ca-file"]; ok {
						caPaths = append(caPaths, path.(string))
					}

					if path, ok := tlsInterface.(map[string]interface{})["ca-path"]; ok {
						caPaths = append(caPaths, path.(string)+"/")
					}
				}
			}
		}
	}

	return nonCAPaths, caPaths
}

// isSecretManagerPath indicates if the given path is a Secret Manager's unique identifier path
func isSecretManagerPath(path string) bool {
	return strings.HasPrefix(path, "secrets:") || strings.HasPrefix(path, "vault:")
}

// isFileStorageConfiguredForDir indicates if file storage is configured for dir.
func isFileStorageConfiguredForDir(fileStorageList []string, dir string) bool {
	for _, storageMount := range fileStorageList {
		if asdbv1.IsPathParentOrSame(storageMount, dir) {
			return true
		}
	}

	return false
}

func validatePodSpec(cluster *asdbv1.AerospikeCluster) error {
	if cluster.Spec.PodSpec.HostNetwork && asdbv1.GetBool(cluster.Spec.PodSpec.MultiPodPerHost) {
		return fmt.Errorf("host networking cannot be enabled with multi pod per host")
	}

	if err := validateDNS(cluster.Spec.PodSpec.DNSPolicy, cluster.Spec.PodSpec.DNSConfig); err != nil {
		return err
	}

	allContainers := make([]v1.Container, 0, len(cluster.Spec.PodSpec.Sidecars)+len(cluster.Spec.PodSpec.InitContainers))

	allContainers = append(allContainers, cluster.Spec.PodSpec.Sidecars...)
	allContainers = append(allContainers, cluster.Spec.PodSpec.InitContainers...)

	if err := ValidateAerospikeObjectMeta(&cluster.Spec.PodSpec.AerospikeObjectMeta); err != nil {
		return err
	}

	// Duplicate names are not allowed across sidecars and initContainers
	return validatePodSpecContainer(allContainers)
}

func validatePodSpecContainer(containers []v1.Container) error {
	containerNames := map[string]int{}

	for idx := range containers {
		container := &containers[idx]
		// Check for reserved container name
		if container.Name == asdbv1.AerospikeServerContainerName {
			return fmt.Errorf(
				"cannot use reserved container name: %v", container.Name,
			)
		}

		// Check for duplicate names
		if _, ok := containerNames[container.Name]; ok {
			return fmt.Errorf(
				"cannot have duplicate names of containers: %v", container.Name,
			)
		}

		containerNames[container.Name] = 1
	}

	return nil
}

func ValidateAerospikeObjectMeta(aerospikeObjectMeta *asdbv1.AerospikeObjectMeta) error {
	for label := range aerospikeObjectMeta.Labels {
		if label == asdbv1.AerospikeAppLabel || label == asdbv1.AerospikeRackIDLabel ||
			label == asdbv1.AerospikeCustomResourceLabel {
			return fmt.Errorf(
				"label: %s is automatically defined by operator and shouldn't be specified by user",
				label,
			)
		}
	}

	for annotation := range aerospikeObjectMeta.Annotations {
		if annotation == asdbv1.EvictionBlockedAnnotation {
			return fmt.Errorf(
				"annotation: %s is reserved by operator and shouldn't be specified by user",
				annotation,
			)
		}
	}

	return nil
}

func validateDNS(dnsPolicy v1.DNSPolicy, dnsConfig *v1.PodDNSConfig) error {
	if dnsPolicy == v1.DNSDefault {
		return fmt.Errorf("dnsPolicy: Default is not supported")
	}

	if dnsPolicy == v1.DNSNone && dnsConfig == nil {
		return fmt.Errorf("dnsConfig is required field when dnsPolicy is set to None")
	}

	return nil
}

func validateNetworkPolicy(cluster *asdbv1.AerospikeCluster) error {
	networkPolicy := &cluster.Spec.AerospikeNetworkPolicy

	annotations := cluster.Spec.PodSpec.AerospikeObjectMeta.Annotations
	networks := annotations["k8s.v1.cni.cncf.io/networks"]
	networkList := strings.Split(networks, ",")
	networkSet := sets.NewString()

	setNamespaceDefault(networkList, cluster.Namespace)

	networkSet.Insert(networkList...)

	validateNetworkList := func(netList []string, addressType asdbv1.AerospikeNetworkType, listName string) error {
		if netList == nil {
			return fmt.Errorf("%s is required with 'customInterface' %s type", listName, addressType)
		}

		if cluster.Spec.PodSpec.HostNetwork {
			return fmt.Errorf("hostNetwork is not allowed with 'customInterface' network type")
		}

		if !networkSet.HasAll(netList...) {
			return fmt.Errorf(
				"required networks %v not present in pod metadata annotations key `k8s.v1.cni.cncf.io/networks`",
				netList,
			)
		}

		return nil
	}

	if networkPolicy.AccessType == asdbv1.AerospikeNetworkTypeCustomInterface {
		if err := validateNetworkList(
			networkPolicy.CustomAccessNetworkNames,
			"access", "customAccessNetworkNames",
		); err != nil {
			return err
		}
	}

	if networkPolicy.AlternateAccessType == asdbv1.AerospikeNetworkTypeCustomInterface {
		if err := validateNetworkList(
			networkPolicy.CustomAlternateAccessNetworkNames,
			"alternateAccess", "customAlternateAccessNetworkNames",
		); err != nil {
			return err
		}
	}

	if networkPolicy.TLSAccessType == asdbv1.AerospikeNetworkTypeCustomInterface {
		if err := validateNetworkList(
			networkPolicy.CustomTLSAccessNetworkNames,
			"tlsAccess", "customTLSAccessNetworkNames",
		); err != nil {
			return err
		}
	}

	if networkPolicy.TLSAlternateAccessType == asdbv1.AerospikeNetworkTypeCustomInterface {
		if err := validateNetworkList(
			networkPolicy.CustomTLSAlternateAccessNetworkNames,
			"tlsAlternateAccess", "customTLSAlternateAccessNetworkNames",
		); err != nil {
			return err
		}
	}

	if networkPolicy.FabricType == asdbv1.AerospikeNetworkTypeCustomInterface {
		if err := validateNetworkList(
			networkPolicy.CustomFabricNetworkNames,
			"fabric", "customFabricNetworkNames",
		); err != nil {
			return err
		}
	}

	if networkPolicy.TLSFabricType == asdbv1.AerospikeNetworkTypeCustomInterface {
		if err := validateNetworkList(
			networkPolicy.CustomTLSFabricNetworkNames,
			"tlsFabric", "customTLSFabricNetworkNames",
		); err != nil {
			return err
		}
	}

	if err := validateNLBNetworkPolicy(cluster); err != nil {
		return err
	}

	return nil
}

func validateNLBNetworkPolicy(cluster *asdbv1.AerospikeCluster) error {
	networkPolicy := &cluster.Spec.AerospikeNetworkPolicy
	advertiseIPv6 := asdbv1.IsAdvertiseIPv6Enabled(cluster)

	if networkPolicy.AlternateAccessType == asdbv1.AerospikeNetworkTypeNetworkLoadBalancer {
		if networkPolicy.LoadBalancerAlternateAccessAddress == "" {
			return fmt.Errorf("loadBalancerAlternateAccessAddress is required when alternateAccess is 'networkLoadBalancer'")
		}

		if err := validateLoadBalancerAddress(
			networkPolicy.LoadBalancerAlternateAccessAddress, "loadBalancerAlternateAccessAddress", advertiseIPv6,
		); err != nil {
			return err
		}
	}

	if networkPolicy.TLSAlternateAccessType == asdbv1.AerospikeNetworkTypeNetworkLoadBalancer {
		if networkPolicy.LoadBalancerTLSAlternateAccessAddress == "" {
			return fmt.Errorf("loadBalancerTLSAlternateAccessAddress is required " +
				"when tlsAlternateAccess is 'networkLoadBalancer'")
		}

		if err := validateLoadBalancerAddress(
			networkPolicy.LoadBalancerTLSAlternateAccessAddress, "loadBalancerTLSAlternateAccessAddress", advertiseIPv6,
		); err != nil {
			return err
		}

		// Without a TLS service port the TLS endpoints are never written, so the load balancer
		// address would not be advertised, yet the per-pod NodePort Services would still be
		// created and hostPort removed.
		if _, tlsPort := asdbv1.GetServiceTLSNameAndPort(cluster.Spec.AerospikeConfig); tlsPort == nil {
			return fmt.Errorf("tlsAlternateAccess cannot be 'networkLoadBalancer' when no TLS service port is configured")
		}
	}

	return nil
}

// validateLoadBalancerAddress accepts an IPv4 address, an FQDN, or, with advertise-ipv6, an IPv6 address.
func validateLoadBalancerAddress(address, fieldName string, advertiseIPv6 bool) error {
	fldPath := field.NewPath("spec", "aerospikeNetworkPolicy", fieldName)

	if len(k8svalidation.IsValidIP(fldPath, address)) == 0 {
		// Without advertise-ipv6 the server drops IPv6 addresses, leaving nothing to advertise.
		if !advertiseIPv6 && net.ParseIP(address).To4() == nil {
			return fmt.Errorf("%s %q is an IPv6 address: set advertise-ipv6 true in aerospikeConfig.service",
				fieldName, address)
		}

		return nil
	}

	if len(k8svalidation.IsFullyQualifiedDomainName(fldPath, address)) == 0 {
		return nil
	}

	return fmt.Errorf("%s %q must be an IPv4 address, an IPv6 address, or an FQDN", fieldName, address)
}

// validateRevisionUpdateBatchSize checks revisionUpdateStrategy.batchSize. A step's old pods leave
// together through scaleDownRack. In AP that is safe on any number of racks: each batch is
// quiesced and drained to the survivors before it is deleted. In SC quiesce moves master
// ownership, but the roster replicas stay on the leaving pods, so a batch that holds every
// roster replica of some partitions leaves them unavailable and scale-down rolls back on
// every pass. A cluster with an SC namespace therefore gets the rack rules of
// rollingUpdateBatchSize, which keep each partition's replicas in different racks while a
// batch leaves one rack. validateRackCountConstraints also rejects it, like
// rollingUpdateBatchSize, when forceBlockFromRoster leaves only one rack in the roster.
func validateRevisionUpdateBatchSize(cluster *asdbv1.AerospikeCluster) error {
	const fieldPath = "spec.rackConfig.revisionUpdateStrategy.batchSize"

	rackConfig := &cluster.Spec.RackConfig
	if !rackConfig.HasRevisionUpdateBatchSize() {
		return nil
	}

	for _, conf := range getNsConfForNamespaces(rackConfig) {
		if conf.scEnabled {
			return validateBatchSize(rackConfig.RevisionUpdateStrategy.BatchSize, fieldPath, true, cluster)
		}
	}

	return validateIntOrStringField(rackConfig.RevisionUpdateStrategy.BatchSize, fieldPath)
}

// validateBatchSize checks a batch-size field at fieldPath: rollingUpdateBatchSize
// or scaleDownBatchSize. allowSC is false for settings that cannot be used with strong-consistency namespaces.
func validateBatchSize(
	batchSize *intstr.IntOrString, fieldPath string, allowSC bool, cluster *asdbv1.AerospikeCluster,
) error {
	if batchSize == nil {
		return nil
	}

	if err := validateIntOrStringField(batchSize, fieldPath); err != nil {
		return err
	}

	validateRacksForBatchSize := func(rackConfig asdbv1.RackConfig) error {
		if len(rackConfig.Racks) < 2 {
			return fmt.Errorf("can not use %s when number of racks is less than two", fieldPath)
		}

		nsConfsNamespaces := getNsConfForNamespaces(&rackConfig)
		for ns, nsConf := range nsConfsNamespaces {
			if !isNameExist(rackConfig.Namespaces, ns) {
				return fmt.Errorf(
					"can not use %s when there is any non-rack enabled namespace %s", fieldPath, ns,
				)
			}

			if nsConf.noOfRacksForNamespaces <= 1 {
				return fmt.Errorf(
					"can not use %s when namespace `%s` is configured in only one rack", fieldPath, ns,
				)
			}

			if nsConf.replicationFactor <= 1 {
				return fmt.Errorf(
					"can not use %s when namespace `%s` is configured with replication-factor 1", fieldPath,
					ns,
				)
			}

			// If Strong Consistency is enabled, then scaleDownBatchSize can't be used
			if !allowSC && nsConf.scEnabled {
				return fmt.Errorf(
					"can not use %s when namespace `%s` is configured with Strong Consistency", fieldPath,
					ns,
				)
			}
		}

		return nil
	}

	// validate rackConf from spec
	if err := validateRacksForBatchSize(cluster.Spec.RackConfig); err != nil {
		return err
	}

	// If the status is not nil, validate rackConf from status to restrict batch-size update
	// when old rackConfig is not valid for batch-size
	if cluster.Status.AerospikeConfig != nil {
		if err := validateRacksForBatchSize(cluster.Status.RackConfig); err != nil {
			return fmt.Errorf("status invalid for %s: update, %v", fieldPath, err)
		}
	}

	return nil
}

func validateIntOrStringField(value *intstr.IntOrString, fieldPath string) error {
	randomNumber := 100
	// Just validate if value is valid number or string.
	count, err := intstr.GetScaledValueFromIntOrPercent(value, randomNumber, false)
	if err != nil {
		return err
	}

	// Only negative is not allowed. Any big number can be given.
	if count < 0 {
		return fmt.Errorf("can not use negative %s: %s", fieldPath, value.String())
	}

	if value.Type == intstr.String && count > 100 {
		return fmt.Errorf("%s: %s must not be greater than 100 percent", fieldPath, value.String())
	}

	return nil
}

func validateMaxUnavailable(cluster *asdbv1.AerospikeCluster) (admission.Warnings, error) {
	var warnings admission.Warnings

	if asdbv1.GetBool(cluster.Spec.DisablePDB) {
		warnings = append(warnings, fmt.Sprintf("Spec field 'spec.maxUnavailable' will be omitted from Custom Resource (CR) "+
			"because 'spec.disablePDB' is true."))

		// PDB is disabled, no further validation required
		return warnings, nil
	}

	if err := validateIntOrStringField(cluster.Spec.MaxUnavailable, "spec.maxUnavailable"); err != nil {
		return warnings, err
	}

	safeMaxUnavailable := int(cluster.Spec.Size)

	// If Size is 1, then ignore it for maxUnavailable calculation as it will anyway result in data loss
	if safeMaxUnavailable == 1 {
		return warnings, nil
	}

	for idx := range cluster.Spec.RackConfig.Racks {
		rack := &cluster.Spec.RackConfig.Racks[idx]
		nsList := rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})

		for _, nsInterface := range nsList {
			rfInterface, exists := nsInterface.(map[string]interface{})[asdbv1.ConfKeyReplicationFactor]
			if !exists {
				// Default RF is 2 if not given
				safeMaxUnavailable = 2
				continue
			}

			rf, err := asdbv1.GetIntType(rfInterface)
			if err != nil {
				return warnings, fmt.Errorf("namespace replication-factor %v", err)
			}

			// If RF is 1, then ignore it for maxUnavailable calculation as it will anyway result in data loss
			if rf == 1 {
				continue
			}

			if rf < safeMaxUnavailable {
				safeMaxUnavailable = rf
			}
		}
	}

	if cluster.Spec.MaxUnavailable.IntValue() >= safeMaxUnavailable {
		return warnings, fmt.Errorf("maxUnavailable %s is invalid: value must be less than the minimum "+
			"replication factor (%d) to avoid data loss. Set maxUnavailable to at most %d",
			cluster.Spec.MaxUnavailable.String(), safeMaxUnavailable, safeMaxUnavailable-1)
	}

	return warnings, nil
}

// initVersionGatedFeature is a feature that the init container implements, so it needs a minimum init version.
type initVersionGatedFeature struct {
	isEnabled  func(cluster *asdbv1.AerospikeCluster) bool
	name       string // used in error messages
	minVersion string
	docURL     string // optional, added to error messages
}

// initVersionGatedFeatures lists every feature gated on the init container version.
// Add an entry here to gate a new one.
var initVersionGatedFeatures = []initVersionGatedFeature{
	{
		name:       "enableDynamicConfigUpdate flag",
		minVersion: minInitVersionForDynamicConf,
		docURL:     "https://aerospike.com/docs/cloud/kubernetes/operator/Cluster-configuration-settings#spec",
		isEnabled: func(cluster *asdbv1.AerospikeCluster) bool {
			return asdbv1.GetBool(cluster.Spec.EnableDynamicConfigUpdate)
		},
	},
	{
		name:       "'networkLoadBalancer' network type",
		minVersion: minInitVersionForNLB,
		isEnabled: func(cluster *asdbv1.AerospikeCluster) bool {
			return cluster.Spec.AerospikeNetworkPolicy.UsesNetworkLoadBalancer()
		},
	},
	{
		name:       "advertise-ipv6",
		minVersion: minInitVersionForIPv6,
		isEnabled:  asdbv1.IsAdvertiseIPv6Enabled,
	},
}

// validateInitVersionGatedFeatures checks each feature the cluster uses against the spec init image and
// the running pods' init images, as a warm restart reuses the akoinit binary already in the pod.
func validateInitVersionGatedFeatures(cluster *asdbv1.AerospikeCluster) error {
	specInitVersion, err := asdbv1.GetImageVersion(asdbv1.GetAerospikeInitContainerImage(cluster))
	if err != nil {
		return err
	}

	var (
		minRunningInitVersion string
		lessThan              bool
	)

	for idx := range initVersionGatedFeatures {
		feature := &initVersionGatedFeatures[idx]
		if !feature.isEnabled(cluster) {
			continue
		}

		lessThan, err = isInitVersionLessThan(specInitVersion, feature.minVersion)
		if err != nil {
			return err
		}

		if lessThan {
			return feature.newError(fmt.Sprintf("init container version %s is less than %s",
				specInitVersion, feature.minVersion))
		}

		// No running pods on create.
		if len(cluster.Status.Pods) == 0 {
			continue
		}

		if minRunningInitVersion == "" {
			if minRunningInitVersion, err = getMinRunningInitVersion(cluster.Status.Pods); err != nil {
				return err
			}
		}

		lessThan, err = isInitVersionLessThan(minRunningInitVersion, feature.minVersion)
		if err != nil {
			return err
		}

		if lessThan {
			return feature.newError(fmt.Sprintf("some pods are running init container version %s, which is less than %s."+
				" Upgrade the init container image and let the pods restart first",
				minRunningInitVersion, feature.minVersion))
		}
	}

	return nil
}

// newError reports that the cluster uses the feature with too old an init container.
func (feature *initVersionGatedFeature) newError(reason string) error {
	if feature.docURL == "" {
		return fmt.Errorf("cannot use %s, %s", feature.name, reason)
	}

	return fmt.Errorf("cannot use %s, %s. Please visit %s for more details about %s",
		feature.name, reason, feature.docURL, feature.name)
}

// isInitVersionLessThan reports whether initVersion is less than minVersion.
func isInitVersionLessThan(initVersion, minVersion string) (bool, error) {
	val, err := lib.CompareVersions(initVersion, minVersion)
	if err != nil {
		return false, fmt.Errorf("failed to check init image version: %v", err)
	}

	return val < 0, nil
}

func validateOperationUpdate(oldSpec, newSpec *asdbv1.AerospikeClusterSpec,
	status *asdbv1.AerospikeClusterStatus) error {
	if len(newSpec.Operations) == 0 {
		return nil
	}

	newOp := &newSpec.Operations[0]

	var oldOp *asdbv1.OperationSpec

	if len(oldSpec.Operations) != 0 {
		oldOp = &oldSpec.Operations[0]
	}

	if oldOp != nil && oldOp.ID == newOp.ID && !reflect.DeepEqual(oldOp, newOp) {
		return fmt.Errorf("operation %s cannot be updated", newOp.ID)
	}

	allPodNames := asdbv1.GetAllPodNames(status.Pods)

	podSet := sets.New(newSpec.Operations[0].PodList...)
	if !allPodNames.IsSuperset(podSet) {
		return fmt.Errorf("invalid pod names in operation %v", podSet.Difference(allPodNames).UnsortedList())
	}

	// Don't allow any on-demand operation along with these cluster change:
	// 1- scale up
	// 2- racks added or removed
	// 3- image update
	// New pods won't be available for operation
	if !reflect.DeepEqual(newSpec.Operations, status.Operations) {
		switch {
		case newSpec.Size > status.Size:
			return fmt.Errorf("cannot change Spec.Operations along with cluster scale-up")
		case len(newSpec.RackConfig.Racks) != len(status.RackConfig.Racks) ||
			len(newSpec.RackConfig.Racks) != len(oldSpec.RackConfig.Racks):
			return fmt.Errorf("cannot change Spec.Operations along with rack addition/removal")
		case newSpec.Image != status.Image || newSpec.Image != oldSpec.Image:
			return fmt.Errorf("cannot change Spec.Operations along with image update")
		}
	}

	return nil
}

func getMinRunningInitVersion(pods map[string]asdbv1.AerospikePodStatus) (string, error) {
	minVersion := ""

	for idx := range pods {
		if pods[idx].InitImage != "" {
			version, err := asdbv1.GetImageVersion(pods[idx].InitImage)
			if err != nil {
				return "", err
			}

			if minVersion == "" {
				minVersion = version
				continue
			}

			val, err := lib.CompareVersions(version, minVersion)
			if err != nil {
				return "", fmt.Errorf("failed to check image version: %v", err)
			}

			if val < 0 {
				minVersion = version
			}
		} else {
			return baseInitVersion, nil
		}
	}

	return minVersion, nil
}

func validateUsersAuthModeUpdate(oldUsers, newUsers []asdbv1.AerospikeUserSpec) error {
	if len(oldUsers) == 0 {
		return nil
	}

	oldUsersMap := make(map[string]asdbv1.AerospikeUserSpec)
	for _, userSpec := range oldUsers {
		oldUsersMap[userSpec.Name] = userSpec
	}

	for _, userSpec := range newUsers {
		if oldUserSpec, found := oldUsersMap[userSpec.Name]; found {
			if oldUserSpec.AuthMode == asdbv1.AerospikeAuthModePKIOnly && asdbv1.IsAuthModeInternal(userSpec.AuthMode) {
				return fmt.Errorf("user %s is not allowed to update authMode from PKI to Internal", userSpec.Name)
			}
		}
	}

	return nil
}

func validatePKIAuthSupportForEE(spec *asdbv1.AerospikeClusterSpec) error {
	if !asdbv1.IsEnterprise(spec.Image) {
		return nil
	}

	if !hasPKIOnlyUser(spec) {
		return nil
	}

	version, err := asdbv1.GetImageVersion(spec.Image)
	if err != nil {
		return fmt.Errorf("failed to get Aerospike server version: %w", err)
	}

	val, err := lib.CompareVersions(version, minVersionForEnterprisePKIOnlyAuthMode)
	if err != nil {
		return fmt.Errorf("failed to compare Aerospike server version: %w", err)
	}

	if val < 0 {
		return fmt.Errorf(
			"PKIOnly authMode requires Enterprise Edition version %s or later (found version %s)",
			minVersionForEnterprisePKIOnlyAuthMode, version,
		)
	}

	return nil
}

// hasPKIOnlyUser checks if any user in the spec has PKIOnly authentication mode.
func hasPKIOnlyUser(spec *asdbv1.AerospikeClusterSpec) bool {
	if spec.AerospikeAccessControl == nil {
		return false
	}

	for _, user := range spec.AerospikeAccessControl.Users {
		if user.AuthMode == asdbv1.AerospikeAuthModePKIOnly {
			return true
		}
	}

	return false
}

// validateTLSAndPKIOnlyUpdate blocks upgrading to TLS and PKIOnly in a single update.
// When enabling TLS with PKIOnly, ACL reconciliation happens during rolling restart
// before all pods have TLS. If admin is set to PKIOnly (nopassword), the operator cannot connect
// to non-TLS pods because PKI auth requires TLS certificates.
func validateTLSAndPKIOnlyUpdate(oldSpec, newSpec *asdbv1.AerospikeClusterSpec,
	status *asdbv1.AerospikeClusterStatus) error {
	oldTLSName, _ := asdbv1.GetServiceTLSNameAndPort(oldSpec.AerospikeConfig)
	newTLSName, _ := asdbv1.GetServiceTLSNameAndPort(newSpec.AerospikeConfig)
	hasPKIUser := hasPKIOnlyUser(newSpec)

	// Check if TLS is being enabled
	if oldTLSName == "" && newTLSName != "" {
		if hasPKIUser {
			return fmt.Errorf("cannot enable TLS and PKIOnly authMode in a single update; " +
				"first enable TLS, then switch to PKIOnly auth mode")
		}
	}

	// Block PKIOnly if TLS rollout is still in progress
	if hasPKIUser && status != nil && status.AerospikeConfig != nil {
		statusTLSName, _ := asdbv1.GetServiceTLSNameAndPort(status.AerospikeConfig)
		// Spec has TLS but status doesn't = TLS rollout in progress
		if newTLSName != "" && statusTLSName == "" {
			return fmt.Errorf("cannot enable PKIOnly authMode while TLS rollout is in progress; " +
				"wait for TLS to be fully deployed first")
		}
	}

	return nil
}

// validateEnforceFIPSAndPKIOnlyUpdate blocks turning on enforce-fips and changing users to PKIOnly in a single update.
// It also blocks turning on enforce-fips before the operator has applied an earlier change to PKIOnly.
func validateEnforceFIPSAndPKIOnlyUpdate(oldSpec, newSpec *asdbv1.AerospikeClusterSpec,
	oldStatus *asdbv1.AerospikeClusterStatus) error {
	if asdbv1.IsFIPSEnforced(oldSpec) || !asdbv1.IsFIPSEnforced(newSpec) {
		return nil
	}

	newUsers := asdbv1.GetUsersFromSpec(newSpec)

	// changesToPKIOnly checks if any user changes from Internal to PKIOnly.
	changesToPKIOnly := func(accessControl *asdbv1.AerospikeAccessControlSpec) bool {
		if accessControl == nil {
			return false
		}

		for idx := range accessControl.Users {
			user := &accessControl.Users[idx]
			if asdbv1.IsAuthModeInternal(user.AuthMode) &&
				newUsers[user.Name].AuthMode == asdbv1.AerospikeAuthModePKIOnly {
				return true
			}
		}

		return false
	}

	// Block enforce-fips if a user is PKIOnly in the new spec but still Internal in:
	// 1. the old spec: both changes are in the same update.
	// 2. the old status: the operator has not applied the earlier PKIOnly change yet.
	if changesToPKIOnly(oldSpec.AerospikeAccessControl) || changesToPKIOnly(oldStatus.AerospikeAccessControl) {
		return fmt.Errorf(
			"cannot set service.%s to true and change users to PKIOnly authMode in a single update; "+
				"first change all users to PKIOnly and wait for the rollout to complete, then set service.%s to true",
			asdbv1.ConfKeyEnforceFIPS, asdbv1.ConfKeyEnforceFIPS,
		)
	}

	return nil
}

// nsNamesFromRFChanges extracts the set of unique namespace names from a set of "name@rackID" keys.
// It is used to convert the internal per-rack tracking format back to plain namespace names for
// error messages and the "one namespace at a time" rule.
func nsNamesFromRFChanges(rfChanges sets.Set[string]) sets.Set[string] {
	nsNames := make(sets.Set[string])

	for nsRackID := range rfChanges {
		if parts := strings.SplitN(nsRackID, "@", 2); len(parts) == 2 {
			nsNames.Insert(parts[0])
		}
	}

	return nsNames
}

// filterActualRFChanges returns the subset of existingNsNames (namespaces present in both old and
// new specs) whose replication-factor value genuinely changed. Comparing values directly avoids
// the noise introduced by JSON patch index shifts when namespaces are added or removed.
func filterActualRFChanges(
	existingNsNames sets.Set[string],
	oldNsRFMap, newNsRFMap map[string]int,
) sets.Set[string] {
	actualChanges := make(sets.Set[string])

	for nsRackID := range existingNsNames {
		if oldNsRFMap[nsRackID] != newNsRFMap[nsRackID] {
			actualChanges.Insert(nsRackID)
		}
	}

	return actualChanges
}

// validateReplicationFactorUpdateRestrictions validates that if replication-factor is modified for
// any namespace then:
//  1. Only one namespace's replication-factor can be changed at a time.
//  2. No other fields in the entire aerospikecluster spec can be modified alongside the RF change.
//
// Two comparisons are performed:
//   - oldSpec → newSpec: rejects invalid changes in a single update.
//   - statusSpec → newSpec: rejects updates that would create invalid drift from the deployed state.
func validateReplicationFactorUpdateRestrictions(oldObj, newObj *asdbv1.AerospikeCluster) error {
	// Build the deployed-status namespace set once so it can be reused across both checks.
	// It is used in the first comparison to detect RF changes on namespaces that have been
	// added to the spec but not yet rolled out.
	var (
		statusToSpec  *asdbv1.AerospikeClusterSpec
		statusNsNames sets.Set[string]
	)

	if newObj.Status.AerospikeConfig != nil {
		var err error

		statusToSpec, err = asdbv1.CopyStatusToSpec(&newObj.Status.AerospikeClusterStatusSpec)
		if err != nil {
			return fmt.Errorf("failed to copy status to spec for comparison: %v", err)
		}

		statusNsNames, _ = getAllNamespaceNamesAndRFMap(statusToSpec)
	}

	// First check: validate changes from the persisted spec to the new spec.
	// statusNsNames is passed so we can flag RF changes on not-yet-deployed namespaces.
	if err := validateReplicationFactorUpdateComparison(&oldObj.Spec, newObj, statusNsNames); err != nil {
		return err
	}

	// Second check: validate that the new spec is also valid relative to deployed status.
	// This catches drift scenarios where status diverged from the previous spec.
	if statusToSpec != nil {
		if err := validateReplicationFactorUpdateComparison(statusToSpec, newObj, nil); err != nil {
			return err
		}
	}

	return nil
}

// validateReplicationFactorUpdateComparison checks replication-factor update restrictions by
// comparing oldSpec against newObj.Spec.
//
// statusNsNames, when non-nil, is the set of "name@rackID" keys present in the currently
// deployed status. It is used to detect RF changes on namespaces that exist in the spec but
// have not yet been fully deployed, which must also be blocked.
func validateReplicationFactorUpdateComparison(
	oldSpec *asdbv1.AerospikeClusterSpec,
	newObj *asdbv1.AerospikeCluster,
	statusNsNames sets.Set[string],
) error {
	oldJSON, err := json.Marshal(oldSpec)
	if err != nil {
		return fmt.Errorf("failed to marshal old spec: %v", err)
	}

	newJSON, err := json.Marshal(newObj.Spec)
	if err != nil {
		return fmt.Errorf("failed to marshal new spec: %v", err)
	}

	patch, err := jsonpatch.CreatePatch(oldJSON, newJSON)
	if err != nil {
		return fmt.Errorf("failed to create JSON patch: %v", err)
	}

	var otherSpecChanged bool

	for _, op := range patch {
		if !strings.HasSuffix(op.Path, "/"+asdbv1.ConfKeyReplicationFactor) &&
			op.Path != "/enableDynamicConfigUpdate" &&
			op.Path != "/paused" {
			otherSpecChanged = true
		}
	}

	// Determine which namespaces exist in both specs and compare their RF values directly.
	oldNsNames, oldNsRFMap := getAllNamespaceNamesAndRFMap(oldSpec)
	newNsNames, newNsRFMap := getAllNamespaceNamesAndRFMap(&newObj.Spec)

	namespaceAddedOrRemoved := !oldNsNames.Equal(newNsNames)

	existingNsNames := oldNsNames.Intersection(newNsNames)
	actualRFChanges := filterActualRFChanges(existingNsNames, oldNsRFMap, newNsRFMap)

	// No genuine RF value changes – nothing further to validate.
	if actualRFChanges.Len() == 0 {
		return nil
	}

	// Strip the "@rackID" suffix to get the plain namespace names used in error messages
	// and for the "one namespace at a time" rule.
	rfChangedNamespaces := nsNamesFromRFChanges(actualRFChanges)

	// Rule: only one namespace's replication-factor may be changed per update.
	if len(rfChangedNamespaces) > 1 {
		return fmt.Errorf(
			"cannot update replication-factor for multiple namespaces at the same time; "+
				"changed namespaces: %v",
			rfChangedNamespaces.UnsortedList(),
		)
	}

	// If a deployed-status set was provided, verify that every RF-changed namespace already
	// exists there. An RF change on a namespace that hasn't been deployed yet is not allowed.
	if statusNsNames != nil && !statusNsNames.HasAll(actualRFChanges.UnsortedList()...) {
		return fmt.Errorf(
			"cannot update replication-factor for namespace %v: namespace addition rollout is still in progress",
			rfChangedNamespaces.UnsortedList(),
		)
	}

	// Rule: no other spec fields may be modified alongside a replication-factor change.
	if otherSpecChanged || namespaceAddedOrRemoved {
		return fmt.Errorf(
			"cannot update replication-factor for namespace %v alongside any other spec change "+
				"or in-progress namespace rollout; apply the change in a separate update",
			rfChangedNamespaces.UnsortedList(),
		)
	}

	if !ptr.Deref(newObj.Spec.EnableDynamicConfigUpdate, false) {
		return fmt.Errorf(
			"replication-factor update for namespace %v requires "+
				"'spec.enableDynamicConfigUpdate' to be set to true",
			rfChangedNamespaces.UnsortedList(),
		)
	}

	return nil
}

// validateReplicationFactorConsistencyAcrossRacks validates that the same namespace
// has the same replication-factor value across all racks.
func validateReplicationFactorConsistencyAcrossRacks(racks []asdbv1.Rack) error {
	// nsRFMap tracks the first replication-factor seen for each namespace.
	// Key: namespace name, Value: replication-factor (normalized int)
	nsRFMap := make(map[string]int)

	for rackIdx := range racks {
		rack := racks[rackIdx]

		nsList, ok := rack.AerospikeConfig.Value[asdbv1.ConfKeyNamespace].([]interface{})
		if !ok {
			continue
		}

		for _, nsInterface := range nsList {
			ns, ok := nsInterface.(map[string]interface{})
			if !ok {
				continue
			}

			nsName, ok := ns[asdbv1.ConfKeyName].(string)
			if !ok {
				continue
			}

			currentRF, err := validation.GetNamespaceReplicationFactor(ns)
			if err != nil {
				return fmt.Errorf("invalid replication-factor for namespace %q in rack %d: %w",
					nsName, rack.ID, err)
			}

			if existingRF, seen := nsRFMap[nsName]; seen {
				if existingRF != currentRF {
					return fmt.Errorf(
						"namespace %q has different replication-factor values across racks "+
							"(found %d and %d); replication-factor must be the same in every rack",
						nsName, existingRF, currentRF,
					)
				}
			} else {
				nsRFMap[nsName] = currentRF
			}
		}
	}

	return nil
}
