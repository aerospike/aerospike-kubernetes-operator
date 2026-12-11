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
