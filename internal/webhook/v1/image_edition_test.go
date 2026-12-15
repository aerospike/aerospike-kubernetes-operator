package v1

import (
	"testing"
)

// TestIsEnterprise checks that only the last part of the repository name decides enterprise.
func TestIsEnterprise(t *testing.T) {
	tests := []struct {
		image string
		want  bool
	}{
		{image: "aerospike/aerospike-server-enterprise:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "registry.federal.example.gov/aerospike/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "enterprise.corp.com/aerospike/aerospike-server-federal:8.2.1.0", want: false},
		{image: "registry.corp.com/enterprise/aerospike-server-federal:8.2.1.0", want: false},
		{image: "aerospike/aerospike-server:8.2.1.0", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.image, func(t *testing.T) {
			if got := isEnterprise(tc.image); got != tc.want {
				t.Errorf("isEnterprise(%q) = %v, want %v", tc.image, got, tc.want)
			}
		})
	}
}
