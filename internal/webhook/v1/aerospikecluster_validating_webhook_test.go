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
