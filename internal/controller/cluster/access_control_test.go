/*
Copyright 2026.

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
	"slices"
	"testing"

	as "github.com/aerospike/aerospike-client-go/v8"
	astypes "github.com/aerospike/aerospike-client-go/v8/types"
	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

func TestPrivilegeConversionRoundTrip(t *testing.T) {
	want := []string{"read", "read-write.test.demo", "backup-admin", "restore-admin"}

	privileges, err := privilegeStringToAerospikePrivilege(want)
	if err != nil {
		t.Fatalf("to aerospike privileges: %v", err)
	}

	got, err := AerospikePrivilegeToPrivilegeString(privileges)
	if err != nil {
		t.Fatalf("to privilege strings: %v", err)
	}

	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	if _, err := privilegeStringToAerospikePrivilege([]string{"not-a-privilege"}); err == nil {
		t.Error("expected an error for an unknown privilege")
	}
}

func TestNeedsPasswordDisabled(t *testing.T) {
	const (
		pkiOnly  = asdbv1.AerospikeAuthModePKIOnly
		internal = asdbv1.AerospikeAuthModeInternal
	)

	tests := []struct {
		name       string
		specMode   asdbv1.AerospikeAuthMode
		statusMode asdbv1.AerospikeAuthMode
		found      bool
		wasFederal bool
		want       bool
	}{
		{name: "new PKIOnly user", specMode: pkiOnly, want: true},
		{name: "Internal to PKIOnly", specMode: pkiOnly, statusMode: internal, found: true, want: true},
		{name: "no authMode to PKIOnly", specMode: pkiOnly, found: true, want: true},
		{
			name:     "PKIOnly user from federal",
			specMode: pkiOnly, statusMode: pkiOnly, found: true, wasFederal: true, want: true,
		},
		{name: "new PKIOnly user during federal upgrade", specMode: pkiOnly, wasFederal: true, want: true},
		{name: "existing PKIOnly user", specMode: pkiOnly, statusMode: pkiOnly, found: true},
		{name: "new Internal user", specMode: internal},
		{name: "existing Internal user", specMode: internal, statusMode: internal, found: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := needsPasswordDisabled(
				&asdbv1.AerospikeUserSpec{AuthMode: tc.specMode}, &asdbv1.AerospikeUserSpec{AuthMode: tc.statusMode},
				tc.found, tc.wasFederal,
			)
			if got != tc.want {
				t.Errorf("got %t, want %t", got, tc.want)
			}
		})
	}
}

func TestIsPasswordAlreadyDisabled(t *testing.T) {
	forbidden := &as.AerospikeError{ResultCode: astypes.FORBIDDEN_PASSWORD}

	tests := []struct {
		err      as.Error
		name     string
		password string
		want     bool
	}{
		{name: "nopassword already set", password: noPassword, err: forbidden, want: true},
		{name: "no error", password: noPassword},
		{name: "another error", password: noPassword, err: &as.AerospikeError{ResultCode: astypes.INVALID_CREDENTIAL}},
		{name: "real password", password: "secret-password", err: forbidden},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPasswordAlreadyDisabled(tc.password, tc.err); got != tc.want {
				t.Errorf("got %t, want %t", got, tc.want)
			}
		})
	}
}
