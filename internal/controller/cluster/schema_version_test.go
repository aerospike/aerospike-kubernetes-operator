package cluster

import (
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/record"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-kubernetes-operator/v4/pkg/configschema"
)

func TestConfigSchemaVersion(t *testing.T) {
	allowFallback := &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: true}

	tests := []struct {
		policy *asdbv1.ValidationPolicySpec
		name   string
		// unvalidated is the operator's setting that lets a version run without a schema.
		unvalidated string
		version     string
		want        string
		wantEvent   string
		wantSkip    bool
	}{
		{name: "own schema", version: "8.2.0.1", policy: allowFallback, want: "8.2.0.1"},
		{
			name: "own schema ignores the operator setting", version: "8.2.0.1", unvalidated: "true",
			want: "8.2.0.1",
		},
		{
			name: "fallback records an event", version: "8.2.5.0", policy: allowFallback, want: "8.2.0",
			wantEvent: "Warning ConfigSchemaFallback Server version 8.2.5.0 has no config schema; " +
				"computing config changes with the 8.2.0 schema",
		},
		{
			name: "fallback covers a patch of a minor without a schema", version: "8.2.5.3", policy: allowFallback,
			want: "8.2.0",
			wantEvent: "Warning ConfigSchemaFallback Server version 8.2.5.3 has no config schema; " +
				"computing config changes with the 8.2.0 schema",
		},
		{name: "fallback does not cross a major", version: "8.3.0.0", policy: allowFallback, want: "8.3.0.0"},
		{name: "no validation policy keeps the version", version: "8.2.5.0", want: "8.2.5.0"},
		{name: "fallback does not cross an epoch", version: "9.0.0.0", policy: allowFallback, want: "9.0.0.0"},
		{
			name: "runs without a schema when the operator allows it", version: "8.2.5.0", unvalidated: "true",
			wantSkip: true,
			wantEvent: "Warning ConfigSchemaSkipped Server version 8.2.5.0 has no config schema; " +
				"applying config changes by a restart",
		},
		{
			name: "fallback wins over running without a schema", version: "8.2.5.0", unvalidated: "true",
			policy: allowFallback, want: "8.2.0",
			wantEvent: "Warning ConfigSchemaFallback Server version 8.2.5.0 has no config schema; " +
				"computing config changes with the 8.2.0 schema",
		},
		{
			name: "a new major runs without a schema when the operator allows it", version: "8.3.0.0",
			unvalidated: "true", policy: allowFallback, wantSkip: true,
			wantEvent: "Warning ConfigSchemaSkipped Server version 8.3.0.0 has no config schema; " +
				"applying config changes by a restart",
		},
	}

	prev := configschema.SetResolver(configschema.NewResolver(configschema.SchemaMap{"8.2.0": "{}"}))

	t.Cleanup(func() { configschema.SetResolver(prev) })

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, tc.unvalidated)

			recorder := record.NewFakeRecorder(10)
			r := &SingleClusterReconciler{
				Log: logr.Discard(),
				aeroCluster: &asdbv1.AerospikeCluster{
					Spec: asdbv1.AerospikeClusterSpec{ValidationPolicy: tc.policy},
				},
				Recorder: recorder,
			}

			got, skip := r.configSchemaVersion(tc.version)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.wantSkip, skip)

			if tc.wantEvent == "" {
				require.Empty(t, recorder.Events)
				return
			}

			require.Len(t, recorder.Events, 1)
			require.Equal(t, tc.wantEvent, <-recorder.Events)
		})
	}
}
