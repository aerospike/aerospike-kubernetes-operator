package validation

import (
	"strings"
	"testing"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// TestValidateTLSProtocolsMode checks protocols against the server's FIPS and non-FIPS rules.
func TestValidateTLSProtocolsMode(t *testing.T) {
	conf := func(protocols string) map[string]any {
		block := map[string]any{"name": "t1"}
		if protocols != "" {
			block["protocols"] = protocols
		}

		return map[string]any{
			asdbv1.ConfKeyNetwork: map[string]any{
				asdbv1.ConfKeyNetworkTLS: []any{block},
			},
		}
	}

	tests := []struct {
		protocols string
		wantErr   string
		fips      bool
		wantWarn  bool
	}{
		// FIPS: nothing left after TLS 1.0 and 1.1 are ignored.
		{fips: true, protocols: "TLSv1.1", wantErr: "leave none that FIPS mode allows"},
		{fips: true, protocols: "TLSv1,+TLSv1.1", wantErr: "leave none that FIPS mode allows"},
		{fips: true, protocols: "TLSv1.2,-TLSv1.2", wantErr: "leave none that FIPS mode allows"},
		{fips: true, protocols: "SSLv3", wantErr: "leave none that FIPS mode allows"},
		// FIPS: TLS 1.0 or 1.1 ignored, with a warning.
		{fips: true, protocols: "TLSv1.1,+TLSv1.3", wantWarn: true},
		{fips: true, protocols: "TLSv1.1,+TLSv1.2", wantWarn: true},
		{fips: true, protocols: "all", wantWarn: true},
		// FIPS: nothing to report.
		{fips: true, protocols: "TLSv1.2"},
		{fips: true, protocols: "TLSv1.3"},
		{fips: true, protocols: "all,-TLSv1,-TLSv1.1"},
		{fips: true, protocols: ""},
		// Non-FIPS: a gap between TLSv1.3 and an older version.
		{protocols: "TLSv1.1,+TLSv1.3", wantErr: "but not TLSv1.2 between them"},
		{protocols: "TLSv1,+TLSv1.3", wantErr: "but not TLSv1.1 between them"},
		{protocols: "TLSv1,+TLSv1.2,+TLSv1.3", wantErr: "but not TLSv1.1 between them"},
		// Non-FIPS: no gap.
		{protocols: "TLSv1.1,+TLSv1.2,+TLSv1.3"},
		{protocols: "all,+TLSv1.3"},
		{protocols: "TLSv1.2,+TLSv1.3"},
		{protocols: "TLSv1.3"},
		{protocols: "TLSv1.1"},
		{protocols: ""},
		// A name the operator doesn't know is left to the server.
		{fips: true, protocols: "TLSv13"},
		{protocols: "TLSv1.1,+TLSv1.4"},
		// A missing prefix is left to validateTLSProtocols.
		{protocols: "TLSv1.2,TLSv1.3"},
	}

	for _, tc := range tests {
		name := tc.protocols
		if tc.fips {
			name = "fips " + name
		}

		t.Run(name, func(t *testing.T) {
			warns, err := ValidateTLSProtocolsMode(tc.fips, conf(tc.protocols))

			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}

			if gotWarn := len(warns) > 0; gotWarn != tc.wantWarn {
				t.Errorf("warnings = %q, want warning %v", warns, tc.wantWarn)
			}
		})
	}
}
