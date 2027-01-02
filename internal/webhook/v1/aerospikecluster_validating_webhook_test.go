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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// An empty spec fails validate (no image), so it stands in for a stored spec that newer rules reject.
func TestValidateUpdateSkipsUnchangedSpecDuringDeletion(t *testing.T) {
	deleting := metav1.Now()

	tests := []struct {
		deletionTimestamp *metav1.Time
		name              string
		changeSpec        bool
		wantErr           bool
	}{
		{
			name:              "allows an unchanged spec while the cluster is being deleted",
			deletionTimestamp: &deleting,
		},
		{
			name:    "validates an unchanged spec while the cluster is not being deleted",
			wantErr: true,
		},
		{
			name:              "validates a spec change while the cluster is being deleted",
			deletionTimestamp: &deleting,
			changeSpec:        true,
			wantErr:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldObj := &asdbv1.AerospikeCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "aerocluster", Namespace: "aerospike"},
			}

			newObj := oldObj.DeepCopy()
			newObj.DeletionTimestamp = tt.deletionTimestamp

			if tt.changeSpec {
				newObj.Spec.Size = 3
			}

			_, err := (&AerospikeClusterCustomValidator{}).ValidateUpdate(context.TODO(), oldObj, newObj)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateUpdate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateRevisionUpdateBatchSize(t *testing.T) {
	const singleRack = "can not use spec.rackConfig.revisionUpdateStrategy.batchSize when number of racks is less than two"

	tests := []struct {
		batch        *intstr.IntOrString
		name         string
		wantErr      string
		racks        int
		sc           bool
		notRackAware bool
	}{
		{name: "unset is not checked"},
		{name: "a pod count", batch: ptr.To(intstr.FromInt32(2))},
		{name: "a percentage", batch: ptr.To(intstr.FromString("50%"))},
		{
			name: "a negative pod count", batch: ptr.To(intstr.FromInt32(-1)),
			wantErr: "can not use negative spec.rackConfig.revisionUpdateStrategy.batchSize",
		},
		{
			name: "above 100 percent", batch: ptr.To(intstr.FromString("150%")),
			wantErr: "must not be greater than 100 percent",
		},
		{name: "AP on a single rack", batch: ptr.To(intstr.FromInt32(2)), racks: 1},
		// In SC a batch that holds every roster replica of some partitions makes them
		// unavailable, so the rack rules of rollingUpdateBatchSize apply.
		{name: "SC on a single rack", batch: ptr.To(intstr.FromInt32(2)), racks: 1, sc: true, wantErr: singleRack},
		{
			name: "SC on a single rack at 100 percent", batch: ptr.To(intstr.FromString("100%")),
			racks: 1, sc: true, wantErr: singleRack,
		},
		{name: "SC on two racks", batch: ptr.To(intstr.FromInt32(2)), racks: 2, sc: true},
		{
			name: "SC namespace that is not rack-enabled", batch: ptr.To(intstr.FromInt32(2)),
			racks: 2, sc: true, notRackAware: true, wantErr: "non-rack enabled namespace",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			revisions := make([]string, test.racks)
			for idx := range revisions {
				revisions[idx] = "v1"
			}

			cluster := rackRevisionCluster(4, revisions, nil, []interface{}{nsConfig("test", 2, test.sc)})
			if !test.notRackAware {
				cluster.Spec.RackConfig.Namespaces = []string{"test"}
			}

			cluster.Spec.RackConfig.RevisionUpdateStrategy = &asdbv1.RevisionUpdateStrategy{BatchSize: test.batch}

			err := validateRevisionUpdateBatchSize(cluster)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, test.wantErr)
			}
		})
	}
}

// TestValidateImageUpdateToFederal checks that moving to federal is allowed
// only from a UBI image with enforce-fips true.
func TestValidateImageUpdateToFederal(t *testing.T) {
	const (
		federal = "aerospike/aerospike-server-federal:8.2.0.0"
		ubuntu  = "aerospike/aerospike-server-enterprise:8.2.1.0"
		ubi     = "aerospike/aerospike-server-enterprise-ubi:8.2.1.0"
	)

	spec := func(image string, enforce bool) *asdbv1.AerospikeClusterSpec {
		service := map[string]interface{}{}
		if enforce {
			service[asdbv1.ConfKeyEnforceFIPS] = true
		}

		return &asdbv1.AerospikeClusterSpec{
			Image:           image,
			AerospikeConfig: &asdbv1.AerospikeConfigSpec{Value: map[string]interface{}{asdbv1.ConfKeyService: service}},
		}
	}

	tests := []struct {
		name     string
		oldImage string
		enforce  bool
		wantErr  bool
	}{
		{name: "UBI with enforce-fips", oldImage: ubi, enforce: true},
		{name: "UBI without enforce-fips", oldImage: ubi, wantErr: true},
		{name: "non-UBI without enforce-fips", oldImage: ubuntu, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateImageUpdate(spec(tc.oldImage, tc.enforce), spec(federal, false))
			if (err != nil) != tc.wantErr {
				t.Errorf("validateImageUpdate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestValidateImageUpdateFromFederal checks that moving from federal is allowed
// only to a UBI image with enforce-fips true.
func TestValidateImageUpdateFromFederal(t *testing.T) {
	const (
		federal = "aerospike/aerospike-server-federal:8.2.0.0"
		ubuntu  = "aerospike/aerospike-server-enterprise:8.2.1.0"
		ubi     = "aerospike/aerospike-server-enterprise-ubi:8.2.1.0"
	)

	spec := func(image string, enforce bool) *asdbv1.AerospikeClusterSpec {
		service := map[string]interface{}{}
		if enforce {
			service[asdbv1.ConfKeyEnforceFIPS] = true
		}

		return &asdbv1.AerospikeClusterSpec{
			Image:           image,
			AerospikeConfig: &asdbv1.AerospikeConfigSpec{Value: map[string]interface{}{asdbv1.ConfKeyService: service}},
		}
	}

	tests := []struct {
		name     string
		newImage string
		enforce  bool
		wantErr  bool
	}{
		{name: "UBI with enforce-fips", newImage: ubi, enforce: true},
		{name: "UBI without enforce-fips", newImage: ubi, wantErr: true},
		{name: "non-UBI with enforce-fips", newImage: ubuntu, enforce: true, wantErr: true},
		{name: "non-UBI without enforce-fips", newImage: ubuntu, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateImageUpdate(spec(federal, false), spec(tc.newImage, tc.enforce))
			if (err != nil) != tc.wantErr {
				t.Errorf("validateImageUpdate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestValidateEnforceFIPSAndPKIOnlyUpdate checks that enforce-fips cannot be turned on
// in the same update that changes users from Internal to PKIOnly,
// or before the operator has applied that change.
func TestValidateEnforceFIPSAndPKIOnlyUpdate(t *testing.T) {
	const (
		pkiOnly  = asdbv1.AerospikeAuthModePKIOnly
		internal = asdbv1.AerospikeAuthModeInternal
	)

	users := func(admin, app asdbv1.AerospikeAuthMode) []asdbv1.AerospikeUserSpec {
		return []asdbv1.AerospikeUserSpec{{Name: "admin", AuthMode: admin}, {Name: "app", AuthMode: app}}
	}

	spec := func(enforce bool, users []asdbv1.AerospikeUserSpec) *asdbv1.AerospikeClusterSpec {
		return &asdbv1.AerospikeClusterSpec{
			AerospikeConfig: &asdbv1.AerospikeConfigSpec{Value: map[string]interface{}{
				asdbv1.ConfKeyService: map[string]interface{}{asdbv1.ConfKeyEnforceFIPS: enforce},
			}},
			AerospikeAccessControl: &asdbv1.AerospikeAccessControlSpec{Users: users},
		}
	}

	withoutAccessControl := spec(false, nil)
	withoutAccessControl.AerospikeAccessControl = nil

	tests := []struct {
		oldSpec     *asdbv1.AerospikeClusterSpec
		newSpec     *asdbv1.AerospikeClusterSpec
		name        string
		statusUsers []asdbv1.AerospikeUserSpec
		wantErr     bool
	}{
		{
			name:    "users still Internal in status",
			oldSpec: spec(false, users(pkiOnly, pkiOnly)), newSpec: spec(true, users(pkiOnly, pkiOnly)),
			statusUsers: users(internal, internal), wantErr: true,
		},
		{
			name:    "users without authMode in status",
			oldSpec: spec(false, users(pkiOnly, pkiOnly)), newSpec: spec(true, users(pkiOnly, pkiOnly)),
			statusUsers: users("", ""), wantErr: true,
		},
		{
			name:    "one user still Internal in status",
			oldSpec: spec(false, users(pkiOnly, pkiOnly)), newSpec: spec(true, users(pkiOnly, pkiOnly)),
			statusUsers: users(pkiOnly, internal), wantErr: true,
		},
		{
			name:    "users PKIOnly in status",
			oldSpec: spec(false, users(pkiOnly, pkiOnly)), newSpec: spec(true, users(pkiOnly, pkiOnly)),
			statusUsers: users(pkiOnly, pkiOnly),
		},
		{
			name:    "all users changed to PKIOnly",
			oldSpec: spec(false, users(internal, internal)), newSpec: spec(true, users(pkiOnly, pkiOnly)), wantErr: true,
		},
		{
			name:    "users without authMode changed to PKIOnly",
			oldSpec: spec(false, users("", "")), newSpec: spec(true, users(pkiOnly, pkiOnly)), wantErr: true,
		},
		{
			name:    "one user changed to PKIOnly",
			oldSpec: spec(false, users(pkiOnly, internal)), newSpec: spec(true, users(pkiOnly, pkiOnly)), wantErr: true,
		},
		{
			name:    "users already PKIOnly, no users in status",
			oldSpec: spec(false, users(pkiOnly, pkiOnly)), newSpec: spec(true, users(pkiOnly, pkiOnly)),
		},
		{
			name:    "new PKIOnly user added",
			oldSpec: spec(false, users(pkiOnly, pkiOnly)[:1]), newSpec: spec(true, users(pkiOnly, pkiOnly)),
		},
		{
			name:    "Internal user removed",
			oldSpec: spec(false, users(pkiOnly, internal)), newSpec: spec(true, users(pkiOnly, pkiOnly)[:1]),
			statusUsers: users(pkiOnly, internal),
		},
		{
			name:    "users changed to PKIOnly without enforce-fips",
			oldSpec: spec(false, users(internal, internal)), newSpec: spec(false, users(pkiOnly, pkiOnly)),
		},
		{
			name:    "enforce-fips already true",
			oldSpec: spec(true, users(internal, internal)), newSpec: spec(true, users(pkiOnly, pkiOnly)),
		},
		{
			name:    "no access control in the old spec",
			oldSpec: withoutAccessControl, newSpec: spec(true, users(pkiOnly, pkiOnly)),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldStatus := &asdbv1.AerospikeClusterStatus{}
			if tc.statusUsers != nil {
				oldStatus.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{Users: tc.statusUsers}
			}

			err := validateEnforceFIPSAndPKIOnlyUpdate(tc.oldSpec, tc.newSpec, oldStatus)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateEnforceFIPSAndPKIOnlyUpdate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestValidatePKIAuthSupportForUBI checks that a UBI image gets the same
// minimum version for PKIOnly users as other enterprise images.
func TestValidatePKIAuthSupportForUBI(t *testing.T) {
	tests := []struct {
		name     string
		image    string
		authMode asdbv1.AerospikeAuthMode
		wantErr  bool
	}{
		{name: "PKIOnly at minimum version", image: "aerospike/aerospike-server-enterprise-ubi:8.1.0.0",
			authMode: asdbv1.AerospikeAuthModePKIOnly},
		{name: "PKIOnly below minimum version", image: "aerospike/aerospike-server-enterprise-ubi:8.0.0.0",
			authMode: asdbv1.AerospikeAuthModePKIOnly, wantErr: true},
		{name: "Internal below minimum version", image: "aerospike/aerospike-server-enterprise-ubi:8.0.0.0",
			authMode: asdbv1.AerospikeAuthModeInternal},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := &asdbv1.AerospikeClusterSpec{
				Image: tc.image,
				AerospikeAccessControl: &asdbv1.AerospikeAccessControlSpec{
					Users: []asdbv1.AerospikeUserSpec{
						{Name: asdbv1.AdminUsername, AuthMode: tc.authMode, Roles: []string{"sys-admin", "user-admin"}},
					},
				},
			}

			err := validatePKIAuthSupportForEE(spec)
			if (err != nil) != tc.wantErr {
				t.Errorf("validatePKIAuthSupportForEE() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestValidateImageEdition checks that the edition word is matched anywhere in the image,
// so images that have it only in the registry, path or tag still pass.
func TestValidateImageEdition(t *testing.T) {
	tests := []struct {
		image   string
		wantErr bool
	}{
		{image: "aerospike/aerospike-server-enterprise:8.1.0.0", wantErr: false},
		{image: "aerospike/aerospike-server-federal:8.1.0.0", wantErr: false},
		{image: "harbor.corp/aerospike-enterprise/server:8.1.0.0", wantErr: false},
		{image: "aerospike/aerospike-server:8.1.0.0-enterprise", wantErr: false},
		{image: "registry.corp/federal/aerospike-server:8.1.0.0", wantErr: false},
		{image: "aerospike/aerospike-server:8.1.0.0", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.image, func(t *testing.T) {
			err := validateImage(&asdbv1.AerospikeClusterSpec{Image: tc.image})
			if (err != nil) != tc.wantErr {
				t.Errorf("validateImage() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

// TestValidateOperationUpdateWithRackRevisionChange checks that an unfinished on-demand
// operation and a rack revision change can't overlap, whichever of the two comes first.
func TestValidateOperationUpdateWithRackRevisionChange(t *testing.T) {
	const notAllowed = "cannot change Spec.Operations along with rack revision change"

	operations := []asdbv1.OperationSpec{{Kind: asdbv1.OperationPodRestart, ID: "1"}}
	v1, v2 := []string{"v1", "v1"}, []string{"v2", "v1"}

	tests := []struct {
		name             string
		wantErr          string
		oldRevisions     []string
		newRevisions     []string
		oldOperations    []asdbv1.OperationSpec
		newOperations    []asdbv1.OperationSpec
		statusOperations []asdbv1.OperationSpec
	}{
		{
			name: "both in one update", oldRevisions: v1, newRevisions: v2,
			newOperations: operations, wantErr: notAllowed,
		},
		{
			name: "operation while a revision change is in flight", oldRevisions: v2, newRevisions: v2,
			newOperations: operations, wantErr: notAllowed,
		},
		{
			name: "revision change while an operation is pending", oldRevisions: v1, newRevisions: v2,
			oldOperations: operations, newOperations: operations, wantErr: notAllowed,
		},
		{
			name: "revision change with a finished operation left in spec", oldRevisions: v1, newRevisions: v2,
			oldOperations: operations, newOperations: operations, statusOperations: operations,
		},
		{name: "revision change without an operation", oldRevisions: v1, newRevisions: v2},
		{
			name: "operation without a revision change", oldRevisions: v1, newRevisions: v1,
			newOperations: operations,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			oldObj := rackRevisionCluster(4, test.oldRevisions, nil, nil)
			oldObj.Spec.Operations = test.oldOperations

			// The last reconciled state is always v1, so v2 in the old spec is a change in flight.
			newObj := withStatusRevisions(rackRevisionCluster(4, test.newRevisions, nil, nil), v1)
			newObj.Spec.Operations = test.newOperations
			newObj.Status.Operations = test.statusOperations

			err := validateOperationUpdate(&oldObj.Spec, &newObj.Spec, &newObj.Status)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("got %v, want an error containing %q", err, test.wantErr)
			}
		})
	}
}
