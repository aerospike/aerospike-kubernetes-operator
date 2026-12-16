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
	two := ptr.To(intstr.FromInt32(2))

	tests := []struct {
		batch     *intstr.IntOrString
		name      string
		wantErr   string
		strategy  asdbv1.RevisionUpdateStrategy
		revisions []string
		rf        int
	}{
		{name: "unset is not checked", revisions: []string{"v1"}, rf: 1},
		{name: "ScaleDownFirst on two racks", batch: two, revisions: []string{"v1", "v1"}, rf: 2},
		{name: "ScaleDownFirst on one rack", batch: two, revisions: []string{"v1"}, rf: 2},
		{name: "ScaleDownFirst with replication-factor 1", batch: two, revisions: []string{"v1", "v1"}, rf: 1},
		{
			name: "ScaleUpFirst on one rack with replication-factor 1", batch: two,
			strategy: asdbv1.RevisionUpdateScaleUpFirst, revisions: []string{"v1"}, rf: 1,
		},
		{
			name: "ScaleDownFirst with a negative batch", batch: ptr.To(intstr.FromInt32(-1)),
			revisions: []string{"v1"}, rf: 2,
			wantErr: "can not use negative spec.rackConfig.revisionUpdate.batchSize",
		},
		{
			name: "ScaleUpFirst above 100 percent", batch: ptr.To(intstr.FromString("150%")),
			strategy: asdbv1.RevisionUpdateScaleUpFirst, revisions: []string{"v1"}, rf: 1,
			wantErr: "must not be greater than 100 percent",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := rackRevisionCluster(4, test.revisions, nil, []interface{}{nsConfig("test", test.rf, false)})
			cluster.Spec.RackConfig.Namespaces = []string{"test"}
			cluster.Spec.RackConfig.RevisionUpdate = &asdbv1.RevisionUpdate{Strategy: test.strategy, BatchSize: test.batch}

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
