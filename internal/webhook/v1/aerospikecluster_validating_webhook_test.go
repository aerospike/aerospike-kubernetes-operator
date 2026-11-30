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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
