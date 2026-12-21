/*
Copyright 2021.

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

package v1beta1

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	set "github.com/deckarep/golang-set/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"

	"github.com/aerospike/aerospike-backup-service/v3/pkg/dto"
	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	asdbv1beta1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1beta1"
	backup_service "github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/backup-service"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/utils"
	lib "github.com/aerospike/aerospike-management-lib"
)

// SetupAerospikeBackupServiceWebhookWithManager registers the webhook for AerospikeBackupService in the manager.
func SetupAerospikeBackupServiceWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &asdbv1beta1.AerospikeBackupService{}).
		WithDefaulter(&AerospikeBackupServiceCustomDefaulter{}).
		WithValidator(&AerospikeBackupServiceCustomValidator{reader: mgr.GetAPIReader()}).
		Complete()
}

// +kubebuilder:object:generate=false
// Above marker prevents controller-gen from generating DeepCopy methods,
// as it is used only for temporary operations and does not need to be deeply copied.
type AerospikeBackupServiceCustomDefaulter struct {
	// Default values for various AerospikeBackupService fields
}

var _ admission.Defaulter[*asdbv1beta1.AerospikeBackupService] = &AerospikeBackupServiceCustomDefaulter{}

//nolint:lll // for readability
// +kubebuilder:webhook:path=/mutate-asdb-aerospike-com-v1beta1-aerospikebackupservice,mutating=true,failurePolicy=fail,sideEffects=None,groups=asdb.aerospike.com,resources=aerospikebackupservices,verbs=create;update,versions=v1beta1,name=maerospikebackupservice.kb.io,admissionReviewVersions=v1

// Default implements admission.Defaulter so a webhook will be registered for the type
func (absd *AerospikeBackupServiceCustomDefaulter) Default(_ context.Context,
	backupSvc *asdbv1beta1.AerospikeBackupService,
) error {
	absLog := logf.Log.WithName(namespacedName(backupSvc))

	absLog.Info("Setting defaults for aerospikeBackupService")

	//nolint:staticcheck // SA1019 - backward compat for deprecated Resources field
	if backupSvc.Spec.Resources != nil && backupSvc.Spec.PodSpec.ServiceContainerSpec.Resources == nil {
		backupSvc.Spec.PodSpec.ServiceContainerSpec.Resources = backupSvc.Spec.Resources
	}

	return nil
}

// +kubebuilder:object:generate=false
type AerospikeBackupServiceCustomValidator struct {
	// reader reads the backup service and its ConfigMap straight from the API server. It is created once, with the
	// manager, and shared by all requests.
	reader client.Reader
}

var _ admission.Validator[*asdbv1beta1.AerospikeBackupService] = &AerospikeBackupServiceCustomValidator{}

//nolint:lll // for readability
// +kubebuilder:webhook:path=/validate-asdb-aerospike-com-v1beta1-aerospikebackupservice,mutating=false,failurePolicy=fail,sideEffects=None,groups=asdb.aerospike.com,resources=aerospikebackupservices,verbs=create;update,versions=v1beta1,name=vaerospikebackupservice.kb.io,admissionReviewVersions=v1

// ValidateCreate implements admission.Validator so a webhook will be registered for the type
func (absv *AerospikeBackupServiceCustomValidator) ValidateCreate(_ context.Context,
	backupSvc *asdbv1beta1.AerospikeBackupService,
) (admission.Warnings, error) {
	absLog := logf.Log.WithName(namespacedName(backupSvc))

	absLog.Info("Validate create")

	return validateBackupService(absv.reader, backupSvc)
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type
func (absv *AerospikeBackupServiceCustomValidator) ValidateUpdate(_ context.Context,
	_, backupSvc *asdbv1beta1.AerospikeBackupService) (admission.Warnings, error) {
	absLog := logf.Log.WithName(namespacedName(backupSvc))

	absLog.Info("Validate update")

	return validateBackupService(absv.reader, backupSvc)
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type
func (absv *AerospikeBackupServiceCustomValidator) ValidateDelete(_ context.Context,
	backupSvc *asdbv1beta1.AerospikeBackupService,
) (admission.Warnings, error) {
	absLog := logf.Log.WithName(namespacedName(backupSvc))

	absLog.Info("Validate delete")

	// TODO(user): fill in your validation logic upon object deletion.
	return nil, nil
}

func validateBackupService(
	reader client.Reader, backupSvc *asdbv1beta1.AerospikeBackupService,
) (admission.Warnings, error) {
	version, err := asdbv1beta1.ValidateBackupSvcVersion(backupSvc.Spec.Image)
	if err != nil {
		return nil, err
	}

	if err := validateBackupServiceConfig(reader, backupSvc, version); err != nil {
		return nil, err
	}

	if err := validateOperatorConnection(backupSvc); err != nil {
		return nil, err
	}

	if err := validateBackupServiceSecrets(backupSvc.Spec.SecretMounts); err != nil {
		return nil, err
	}

	if err := validateHTTPSFilesMounted(backupSvc); err != nil {
		return nil, err
	}

	return validateServicePodSpec(backupSvc)
}

// validateOperatorConnection rejects a config where the operator cannot reach the backup service:
// the listener the operator connects to must be enabled, and its TLS settings must be complete.
func validateOperatorConnection(backupSvc *asdbv1beta1.AerospikeBackupService) error {
	if certSpec := backupSvc.Spec.OperatorClientCert; certSpec != nil {
		source := certSpec.SecretCertSource
		if (source.ClientCertFilename == "") != (source.ClientKeyFilename == "") {
			return errors.New("clientCertFilename and clientKeyFilename in spec.operatorClientCert.secretCertSource " +
				"must be set together")
		}
	}

	_, err := backup_service.GetListeners(backupSvc.Spec.Config.Raw, backupSvc.Spec.OperatorClientCert)

	return err
}

func validateBackupServiceConfig(
	reader client.Reader, backupSvc *asdbv1beta1.AerospikeBackupService, version string,
) error {
	var config dto.Config

	if err := yaml.UnmarshalStrict(backupSvc.Spec.Config.Raw, &config); err != nil {
		return err
	}

	// An older backup service does not start with a config that has service.https, even a disabled one.
	if config.ServiceConfig.ServerHTTPS != nil {
		val, err := lib.CompareVersions(version, asdbv1beta1.BackupSvcHTTPSMinVersion)
		if err != nil {
			return fmt.Errorf("check backup service image version: %w", err)
		}

		if val < 0 {
			return fmt.Errorf("service.https needs backup service %s or later, image has %s",
				asdbv1beta1.BackupSvcHTTPSMinVersion, version)
		}
	}

	// An older backup service does not know service.backup.backup-mode, even set to the default scan.
	if config.ServiceConfig.Backup != nil && config.ServiceConfig.Backup.BackupMode != "" {
		val, err := lib.CompareVersions(version, asdbv1beta1.BackupSvcServerModeMinVersion)
		if err != nil {
			return fmt.Errorf("check backup service image version: %w", err)
		}

		if val < 0 {
			return fmt.Errorf("service.backup.backup-mode needs backup service %s or later, image has %s; "+
				"use a newer image or remove the field",
				asdbv1beta1.BackupSvcServerModeMinVersion, version)
		}
	}

	if len(config.BackupRoutines) != 0 {
		return fmt.Errorf("backup-routines field cannot be specified in backup service config")
	}

	if len(config.AerospikeClusters) != 0 {
		return fmt.Errorf("aerospike-clusters field cannot be specified in backup service config")
	}

	// The backup service loads this config merged with the aerospike-clusters and backup-routines that
	// AerospikeBackups added to its ConfigMap, so validate the merged config. Otherwise a change that is valid
	// on its own, such as removing a policy a routine still uses, makes every apply fail and the next pod start
	// crash. A new backup service has no ConfigMap yet, and no AerospikeBackup can add routines or clusters
	// before the controller creates it, so its config is validated alone.
	var (
		clusters map[string]*dto.AerospikeCluster
		routines map[dto.RoutineName]*dto.BackupRoutine
	)

	fullConfig, err := getBackupServiceFullConfig(reader, backupSvc.Name, backupSvc.Namespace)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
	} else {
		clusters, routines = fullConfig.AerospikeClusters, fullConfig.BackupRoutines
	}

	if err := updateValidateBackupSvcConfig(clusters, routines, &config); err != nil {
		return fmt.Errorf("aerospike backup config is not valid %s: %w",
			utils.NamespacedName(backupSvc.Namespace, backupSvc.Name), err)
	}

	return nil
}

// validateHTTPSFilesMounted rejects an enabled service.https whose certificate, key, CA or CRL file is not under a
// Secret mounted in spec.secrets. The backup service reads these files at startup and does not start without them.
func validateHTTPSFilesMounted(backupSvc *asdbv1beta1.AerospikeBackupService) error {
	var config dto.Config

	if err := yaml.Unmarshal(backupSvc.Spec.Config.Raw, &config); err != nil {
		return err
	}

	https := config.ServiceConfig.ServerHTTPS
	if https == nil || https.Disabled {
		return nil
	}

	files := []struct {
		field string
		path  dto.Path
	}{
		{"cert-file", https.CertFile},
		{"key-file", https.KeyFile},
		{"client-ca-file", https.ClientCAFile},
		{"crl-file", https.CRLFile},
	}

	for _, file := range files {
		if file.path == "" {
			continue
		}

		mounted := false

		for idx := range backupSvc.Spec.SecretMounts {
			if asdbv1.IsPathParentOrSame(backupSvc.Spec.SecretMounts[idx].VolumeMount.MountPath, string(file.path)) {
				mounted = true
				break
			}
		}

		if !mounted {
			return fmt.Errorf("service.https.%s %s is not in a mounted Secret; add its Secret to spec.secrets",
				file.field, file.path)
		}
	}

	return nil
}

func validateBackupServiceSecrets(secretMounts []asdbv1beta1.SecretMount) error {
	volumeNameSet := set.NewSet[string]()

	for idx := range secretMounts {
		secret := &secretMounts[idx]

		if volumeNameSet.Contains(secret.VolumeMount.Name) {
			return fmt.Errorf("duplicate volume name %s found in secrets field", secret.VolumeMount.Name)
		}

		volumeNameSet.Add(secret.VolumeMount.Name)
	}

	return nil
}

func validateServicePodSpec(backupSvc *asdbv1beta1.AerospikeBackupService) (admission.Warnings, error) {
	if err := validatePodObjectMeta(&backupSvc.Spec.PodSpec.ObjectMeta); err != nil {
		return nil, err
	}

	return validateResources(backupSvc)
}

func validateResources(backupSvc *asdbv1beta1.AerospikeBackupService) (admission.Warnings, error) {
	var warn admission.Warnings

	//nolint:staticcheck // SA1019 - backward compat for deprecated Resources field
	if backupSvc.Spec.Resources != nil && backupSvc.Spec.PodSpec.ServiceContainerSpec.Resources != nil {
		if !reflect.DeepEqual(backupSvc.Spec.Resources, backupSvc.Spec.PodSpec.ServiceContainerSpec.Resources) {
			return nil, fmt.Errorf("resources mismatch, different resources requirements found in " +
				"spec.resources and spec.podSpec.serviceContainer.resources")
		}

		warn = []string{"spec.resources field is deprecated, " +
			"resources field is now part of spec.podSpec.serviceContainer"}
	}

	if backupSvc.Spec.PodSpec.ServiceContainerSpec.Resources != nil {
		resources := backupSvc.Spec.PodSpec.ServiceContainerSpec.Resources
		if resources.Limits != nil && resources.Requests != nil &&
			((resources.Limits.Cpu().Cmp(*resources.Requests.Cpu()) < 0) ||
				(resources.Limits.Memory().Cmp(*resources.Requests.Memory()) < 0)) {
			return warn, fmt.Errorf("resources.Limits cannot be less than resource.Requests. Resources %v",
				resources)
		}
	}

	return warn, nil
}

func validatePodObjectMeta(objectMeta *asdbv1beta1.AerospikeObjectMeta) error {
	for label := range objectMeta.Labels {
		if label == asdbv1.AerospikeAppLabel || label == asdbv1.AerospikeCustomResourceLabel {
			return fmt.Errorf(
				"label: %s is internally set by operator and shouldn't be specified by user",
				label,
			)
		}
	}

	return nil
}
