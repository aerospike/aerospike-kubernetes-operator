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
	"testing"

	as "github.com/aerospike/aerospike-client-go/v8"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// TestGetClientPolicyAuth checks which login the operator uses.
// Federal and enforce-fips clusters reject password logins, so the operator
// must log in with its client certificate, even on a new cluster.
func TestGetClientPolicyAuth(t *testing.T) {
	const (
		ubiImage      = "aerospike/aerospike-server-enterprise-ubi:8.2.1.0"
		federalImage  = "aerospike/aerospike-server-federal:8.2.1.0"
		adminSecret   = "admin-secret"
		adminPassword = "admin-pass"
	)

	pkiAdmin := asdbv1.AerospikeUserSpec{
		Name:     asdbv1.AdminUsername,
		AuthMode: asdbv1.AerospikeAuthModePKIOnly,
		Roles:    []string{"sys-admin", "user-admin"},
	}

	internalAdmin := asdbv1.AerospikeUserSpec{
		Name:       asdbv1.AdminUsername,
		AuthMode:   asdbv1.AerospikeAuthModeInternal,
		SecretName: adminSecret,
		Roles:      []string{"sys-admin", "user-admin"},
	}

	tests := []struct {
		name         string
		image        string
		admin        *asdbv1.AerospikeUserSpec
		statusAdmin  *asdbv1.AerospikeUserSpec
		wantUser     string
		wantPassword string
		wantAuthMode as.AuthMode
		enforceFIPS  bool
	}{
		{
			name:         "new enterprise cluster with enforce-fips",
			image:        ubiImage,
			enforceFIPS:  true,
			admin:        &pkiAdmin,
			wantAuthMode: as.AuthModePKI,
		},
		{
			name:         "new federal cluster",
			image:        federalImage,
			admin:        &pkiAdmin,
			wantAuthMode: as.AuthModePKI,
		},
		{
			// Security is disabled, so the server ignores the login.
			name:         "enforce-fips without access control",
			image:        ubiImage,
			enforceFIPS:  true,
			wantAuthMode: as.AuthModePKI,
		},
		{
			name:         "enterprise cluster with an Internal admin in status",
			image:        ubiImage,
			admin:        &internalAdmin,
			statusAdmin:  &internalAdmin,
			wantUser:     asdbv1.AdminUsername,
			wantPassword: adminPassword,
			wantAuthMode: as.AuthModeInternal,
		},
		{
			// The admin was changed to PKIOnly, then enforce-fips was set to true
			// before the operator applied the admin change.
			name:         "enforce-fips with an Internal admin still in status",
			image:        ubiImage,
			enforceFIPS:  true,
			admin:        &pkiAdmin,
			statusAdmin:  &internalAdmin,
			wantAuthMode: as.AuthModePKI,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ac := newTestAerospikeCluster(namespace, clusterName)
			ac.Spec.Image = tc.image

			// The cluster config and the rack config share this map.
			if tc.enforceFIPS {
				serviceConf := ac.Spec.AerospikeConfig.Value[asdbv1.ConfKeyService].(map[string]interface{})
				serviceConf[asdbv1.ConfKeyEnforceFIPS] = true
			}

			if tc.admin != nil {
				ac.Spec.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
					Users: []asdbv1.AerospikeUserSpec{*tc.admin},
				}
			}

			if tc.statusAdmin != nil {
				ac.Status.Image = tc.image
				ac.Status.AerospikeAccessControl = &asdbv1.AerospikeAccessControlSpec{
					Users: []asdbv1.AerospikeUserSpec{*tc.statusAdmin},
				}
			}

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: adminSecret, Namespace: namespace},
				Data:       map[string][]byte{"password": []byte(adminPassword)},
			}

			r := newTestReconciler(t, ac, &interceptor.Funcs{}, secret)

			policy := r.getClientPolicy(t.Context())

			require.Equal(t, tc.wantAuthMode, policy.AuthMode)
			require.Equal(t, tc.wantUser, policy.User)
			require.Equal(t, tc.wantPassword, policy.Password)
		})
	}
}
