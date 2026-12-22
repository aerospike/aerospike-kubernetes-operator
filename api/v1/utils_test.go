package v1

import "testing"

func TestParseAllowUnvalidatedVersions(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    bool
		wantErr bool
	}{
		{name: "unset means off"},
		{name: "true", value: "true", want: true},
		{name: "any case with spaces", value: " TRUE ", want: true},
		{name: "false", value: "False"},
		{name: "not a boolean", value: "yes-please", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(AllowUnvalidatedVersionsEnvVar, tc.value)

			got, err := ParseAllowUnvalidatedVersions()
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseAllowUnvalidatedVersions with %q: error = %v, wantErr %v", tc.value, err, tc.wantErr)
			}

			if got != tc.want {
				t.Fatalf("ParseAllowUnvalidatedVersions with %q = %v, want %v", tc.value, got, tc.want)
			}

			// After startup an invalid value counts as off.
			if allowed := AreUnvalidatedVersionsAllowed(); allowed != tc.want {
				t.Fatalf("AreUnvalidatedVersionsAllowed with %q = %v, want %v", tc.value, allowed, tc.want)
			}
		})
	}
}

// TestIsUBIImage checks that "enterprise-ubi" anywhere in the image, in any case, decides UBI.
func TestIsUBIImage(t *testing.T) {
	tests := []struct {
		image string
		want  bool
	}{
		{image: "aerospike/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "registry.corp.com:5000/mirror/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server-enterprise-ubi@sha256:0123abcd", want: true},
		{image: "aerospike/aerospike-server-enterprise-UBI:8.2.1.0", want: true},
		{image: "registry.corp.com/enterprise-ubi/aerospike-server:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server-enterprise:8.2.1.0", want: false},
		{image: "aerospike/aerospike-server-enterprise:8.2.1.0-ubi", want: false},
		{image: "ubi/aerospike-server-enterprise:8.2.1.0", want: false},
		{image: "aerospike/aerospike-server-federal:8.2.1.0", want: false},
		{image: "aerospike/aerospike-server-federal-ubi:8.2.1.0", want: false},
		{image: "", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.image, func(t *testing.T) {
			if got := IsUBIImage(tc.image); got != tc.want {
				t.Errorf("IsUBIImage(%q) = %v, want %v", tc.image, got, tc.want)
			}
		})
	}
}

// TestIsFederal checks that "federal" anywhere in the image, in any case, decides federal.
// The registry, path and tag count too, as on master.
func TestIsFederal(t *testing.T) {
	tests := []struct {
		image string
		want  bool
	}{
		{image: "aerospike/aerospike-server-federal:8.2.1.0", want: true},
		{image: "aerospike-server-federal:8.2.1.0", want: true},
		{image: "registry.corp.com:5000/mirror/aerospike-server-federal:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server-federal@sha256:0123abcd", want: true},
		{image: "aerospike/aerospike-server-Federal:8.2.1.0", want: true},
		{image: "registry.federal.example.gov/aerospike/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "registry.corp.com/federal/aerospike-server:8.2.0.0", want: true},
		{image: "aerospike/aerospike-server-enterprise:8.2.1.0-federal", want: true},
		{image: "aerospike/aerospike-server-enterprise:8.2.1.0", want: false},
		{image: "", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.image, func(t *testing.T) {
			if got := IsFederal(tc.image); got != tc.want {
				t.Errorf("IsFederal(%q) = %v, want %v", tc.image, got, tc.want)
			}
		})
	}
}

// TestIsEnterprise checks that "enterprise" anywhere in the image, in any case, decides enterprise.
// The registry, path and tag count too, as on master.
func TestIsEnterprise(t *testing.T) {
	tests := []struct {
		image string
		want  bool
	}{
		{image: "aerospike/aerospike-server-enterprise:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server-Enterprise:8.2.1.0", want: true},
		{image: "registry.federal.example.gov/aerospike/aerospike-server-enterprise-ubi:8.2.1.0", want: true},
		{image: "enterprise.corp.com/aerospike/aerospike-server-federal:8.2.1.0", want: true},
		{image: "aerospike/aerospike-server:8.2.1.0-enterprise", want: true},
		{image: "aerospike/aerospike-server-federal:8.2.1.0", want: false},
		{image: "aerospike/aerospike-server:8.2.1.0", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.image, func(t *testing.T) {
			if got := IsEnterprise(tc.image); got != tc.want {
				t.Errorf("IsEnterprise(%q) = %v, want %v", tc.image, got, tc.want)
			}
		})
	}
}

// TestIsFIPSEnforced checks that the rack configs decide, and that the cluster
// config counts only when there are no racks.
func TestIsFIPSEnforced(t *testing.T) {
	config := func(enforce interface{}) *AerospikeConfigSpec {
		service := map[string]interface{}{}
		if enforce != nil {
			service[ConfKeyEnforceFIPS] = enforce
		}

		return &AerospikeConfigSpec{Value: map[string]interface{}{ConfKeyService: service}}
	}

	rack := func(id int, enforce interface{}) Rack {
		return Rack{ID: id, AerospikeConfig: *config(enforce)}
	}

	tests := []struct {
		cluster *AerospikeConfigSpec
		name    string
		racks   []Rack
		want    bool
	}{
		{
			name:    "no racks, cluster true",
			cluster: config(true),
			want:    true,
		},
		{
			name:    "no racks, cluster unset",
			cluster: config(nil),
			want:    false,
		},
		{
			name:    "no racks, cluster false",
			cluster: config(false),
			want:    false,
		},
		{
			name:    "every rack overrides cluster true to false",
			cluster: config(true),
			racks:   []Rack{rack(1, false), rack(2, false)},
			want:    false,
		},
		{
			name:    "one rack true",
			cluster: config(nil),
			racks:   []Rack{rack(1, true), rack(2, nil)},
			want:    true,
		},
		{
			name:    "no service section",
			cluster: &AerospikeConfigSpec{Value: map[string]interface{}{}},
			want:    false,
		},
		{
			name: "no aerospikeConfig",
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := &AerospikeClusterSpec{
				AerospikeConfig: tc.cluster,
				RackConfig:      RackConfig{Racks: tc.racks},
			}

			if got := IsFIPSEnforced(spec); got != tc.want {
				t.Errorf("IsFIPSEnforced() = %v, want %v", got, tc.want)
			}
		})
	}
}
