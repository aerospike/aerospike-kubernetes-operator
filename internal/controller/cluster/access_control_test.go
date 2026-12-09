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

package cluster

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// TestGetUserPasswordFederalToEnterprise checks that PKIOnly users get "nopassword"
// on the first reconcile after a move from a federal image to an enterprise image.
// Federal leaves the admin with the default password, so it must be disabled here.
func TestGetUserPasswordFederalToEnterprise(t *testing.T) {
	const (
		federalImage    = "aerospike/aerospike-server-federal:8.1.0.0"
		enterpriseImage = "aerospike/aerospike-server-enterprise-ubi:8.2.1.0"
		appUser         = "app"
	)

	pkiUser := asdbv1.AerospikeUserSpec{
		AuthMode: asdbv1.AerospikeAuthModePKIOnly,
		Roles:    []string{"read-write"},
	}

	// Both users already exist in status as PKIOnly.
	current := map[string]asdbv1.AerospikeUserSpec{
		asdbv1.AdminUsername: pkiUser,
		appUser:              pkiUser,
	}

	tests := []struct {
		want        *string
		name        string
		specImage   string
		statusImage string
		userName    string
	}{
		{
			name:        "admin moving from federal to enterprise",
			specImage:   enterpriseImage,
			statusImage: federalImage,
			userName:    asdbv1.AdminUsername,
			want:        ptr.To("nopassword"),
		},
		{
			name:        "non-admin moving from federal to enterprise",
			specImage:   enterpriseImage,
			statusImage: federalImage,
			userName:    appUser,
			want:        ptr.To("nopassword"),
		},
		{
			name:        "admin already on enterprise",
			specImage:   enterpriseImage,
			statusImage: enterpriseImage,
			userName:    asdbv1.AdminUsername,
			want:        nil,
		},
		{
			name:        "admin still on federal",
			specImage:   federalImage,
			statusImage: federalImage,
			userName:    asdbv1.AdminUsername,
			want:        nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ac := getMinimalCluster()
			ac.Spec.Image = tc.specImage
			ac.Status.Image = tc.statusImage

			r := &SingleClusterReconciler{aeroCluster: ac}

			// PKIOnly users never ask the password provider, so it can be nil.
			got, err := r.getUserPassword(context.Background(), tc.userName, &pkiUser, current, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestGetUserPasswordEnterprise checks the password choice on an enterprise cluster.
// A PKIOnly user gets "nopassword" when its password login may still work.
// An Internal user gets the password from its secret.
func TestGetUserPasswordEnterprise(t *testing.T) {
	const (
		enterpriseImage = "aerospike/aerospike-server-enterprise-ubi:8.2.1.0"
		userName        = "app"
		secretName      = "app-secret"
		password        = "app-pass"
	)

	pkiUser := asdbv1.AerospikeUserSpec{
		AuthMode: asdbv1.AerospikeAuthModePKIOnly,
		Roles:    []string{"read-write"},
	}

	internalUser := asdbv1.AerospikeUserSpec{
		AuthMode:   asdbv1.AerospikeAuthModeInternal,
		SecretName: secretName,
		Roles:      []string{"read-write"},
	}

	tests := []struct {
		current  map[string]asdbv1.AerospikeUserSpec
		want     *string
		userSpec *asdbv1.AerospikeUserSpec
		name     string
	}{
		{
			name:     "new PKIOnly user",
			userSpec: &pkiUser,
			current:  map[string]asdbv1.AerospikeUserSpec{},
			want:     ptr.To("nopassword"),
		},
		{
			name:     "user switching from Internal to PKIOnly",
			userSpec: &pkiUser,
			current:  map[string]asdbv1.AerospikeUserSpec{userName: internalUser},
			want:     ptr.To("nopassword"),
		},
		{
			name:     "new Internal user",
			userSpec: &internalUser,
			current:  map[string]asdbv1.AerospikeUserSpec{},
			want:     ptr.To(password),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ac := getMinimalCluster()
			ac.Spec.Image = enterpriseImage
			ac.Status.Image = enterpriseImage

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace},
				Data:       map[string][]byte{"password": []byte(password)},
			}

			r := newTestReconciler(t, ac, &interceptor.Funcs{}, secret)

			got, err := r.getUserPassword(t.Context(), userName, tc.userSpec, tc.current, r.getPasswordProvider())
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
