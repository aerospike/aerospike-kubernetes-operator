package v1

import (
	"testing"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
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
