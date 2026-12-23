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
