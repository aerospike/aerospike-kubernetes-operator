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

func TestGetImageVersion(t *testing.T) {
	tests := map[string]string{
		"aerospike/aerospike-server-enterprise:8.2.1.0":                                        "8.2.1.0",
		"aerospike/aerospike-server-enterprise:8.2.1.0_1":                                      "8.2.1.0",
		"registry:5000/aerospike-server-enterprise:8.2.2.0-6_20261201T052354Z":                 "8.2.2.0",
		"repo/server:SERVER-3024-legacy-schema-image-8.2.2.0-44-gd45194da8-1_20261217T112116Z": "8.2.2.0",
		"repo/server:SERVER-3024-legacy-schema-image-8.2.2.0-48-ge5601502c-1_20261223T093035Z": "8.2.2.0",
		"repo/server:8.2.2.0-12_20261223T093035Z":                                              "8.2.2.0",
		"repo/server:release-8.3-8.2.2.0-48-ge5601502c-1_20261223T093035Z":                     "8.2.2.0",
		"repo/server:backport-7.2.0.10-to-8.2.2.0-44-gd45194da8_20261217T112116Z":              "8.2.2.0",
		"repo/server:8.2.2.0-x-8.10.10":                                                        "8.10.10",
		"aerospike/aerospike-kubernetes-init:2.2.4":                                            "2.2.4",
	}

	for image, want := range tests {
		got, err := GetImageVersion(image)
		if err != nil || got != want {
			t.Errorf("GetImageVersion(%q) = %q, %v; want %q", image, got, err, want)
		}
	}

	for _, image := range []string{"repo/server:latest", "repo/server", "repo/server:dev"} {
		if v, err := GetImageVersion(image); err == nil {
			t.Errorf("GetImageVersion(%q) = %q; want error", image, v)
		}
	}
}
