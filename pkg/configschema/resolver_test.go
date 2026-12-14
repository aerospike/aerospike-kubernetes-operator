package configschema

import (
	"strings"
	"testing"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// fallbackPolicy is a validation policy that allows the config schema fallback.
func fallbackPolicy() *asdbv1.ValidationPolicySpec {
	return &asdbv1.ValidationPolicySpec{AllowConfigSchemaFallback: true}
}

func testSchemaMap(versions ...string) SchemaMap {
	m := make(SchemaMap, len(versions))
	for _, v := range versions {
		m[v] = "{}"
	}

	return m
}

// Resolve applies one order: the version's own schema, then the cluster's fallback, then
// the operator's permission to run without a schema. When none applies it returns the
// version unchanged and leaves the rejection to the management lib, as before.
func TestResolverResolve(t *testing.T) {
	schemas := testSchemaMap("7.2.0", "8.1.0", "8.1.1", "8.1.2", "8.2.0", "8.4.2", "9.1.9", "9.1.10")

	fellBackTo := func(schemaVersion string) SchemaResolution {
		return SchemaResolution{SchemaVersion: schemaVersion, FellBack: true}
	}

	unchanged := func(version string) SchemaResolution {
		return SchemaResolution{SchemaVersion: version}
	}

	tests := []struct {
		name        string
		version     string
		want        SchemaResolution
		fallback    bool
		unvalidated bool
	}{
		// A version that has its own schema is passed through unchanged.
		{name: "exact four-field version", version: "8.1.2.0", want: unchanged("8.1.2.0")},
		{
			name: "exact with build suffix", version: "8.1.2.1-15_20261008T195914Z",
			want: unchanged("8.1.2.1-15_20261008T195914Z"),
		},
		{
			name: "own schema ignores both settings", version: "8.2.0.3", fallback: true, unvalidated: true,
			want: unchanged("8.2.0.3"),
		},

		// Nothing allowed: the version goes to the lib unchanged, which rejects it.
		{name: "missing minor is left to the lib", version: "8.1.3.0", want: unchanged("8.1.3.0")},
		{name: "missing major is left to the lib", version: "8.3.0.0", want: unchanged("8.3.0.0")},

		// The cluster allows the fallback.
		{name: "missing minor falls back", version: "8.1.3.0", fallback: true, want: fellBackTo("8.1.2")},
		{name: "far minor falls back to highest lower", version: "8.1.9.4", fallback: true, want: fellBackTo("8.1.2")},
		{name: "a patch of a missing minor falls back", version: "8.1.3.7", fallback: true, want: fellBackTo("8.1.2")},
		{name: "dev build falls back", version: "8.2.1.0-17-gcac8d417d", fallback: true, want: fellBackTo("8.2.0")},
		{name: "ordering is by version not by string", version: "9.1.11.0", fallback: true, want: fellBackTo("9.1.10")},
		{name: "never falls back to the major below", version: "8.3.0.0", fallback: true, want: unchanged("8.3.0.0")},
		{name: "never falls back across several majors", version: "8.9.1.0", fallback: true, want: unchanged("8.9.1.0")},
		{name: "never picks a higher schema", version: "8.4.1.0", fallback: true, want: unchanged("8.4.1.0")},
		{
			name: "the same major number in another epoch is another major", version: "9.1.5.0", fallback: true,
			want: unchanged("9.1.5.0"),
		},
		{name: "never crosses an epoch", version: "10.0.0.0", fallback: true, want: unchanged("10.0.0.0")},
		{name: "never falls back to a lower epoch", version: "9.0.4.0", fallback: true, want: unchanged("9.0.4.0")},

		// The operator allows unvalidated versions.
		{name: "runs without a schema", version: "8.1.3.0", unvalidated: true, want: SchemaResolution{Skip: true}},
		{
			name: "fallback wins over running without a schema", version: "8.1.3.0", fallback: true, unvalidated: true,
			want: fellBackTo("8.1.2"),
		},
		{
			name: "a new major runs without a schema", version: "8.3.0.0", fallback: true, unvalidated: true,
			want: SchemaResolution{Skip: true},
		},
		{
			name: "a new epoch runs without a schema", version: "10.0.0.0", fallback: true, unvalidated: true,
			want: SchemaResolution{Skip: true},
		},

		// Nothing is relaxed for a version that cannot be parsed: the lib reports it.
		{name: "invalid version", version: "8.1", fallback: true, unvalidated: true, want: unchanged("8.1")},
	}

	resolver := NewResolver(schemas)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolver.Resolve(tc.version, tc.fallback, tc.unvalidated); got != tc.want {
				t.Fatalf("Resolve(%q) = %+v, want %+v", tc.version, got, tc.want)
			}
		})
	}
}

func TestFallbackWarningNamesTheFieldAndTheLimits(t *testing.T) {
	got := FallbackWarning("8.2.1.0", "8.2.0")

	for _, want := range []string{
		"aerospike server version 8.2.1.0 has no config schema; validating it against the 8.2.0 schema",
		FallbackField + " is true",
		"Parameters added after 8.2.0 are rejected",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("FallbackWarning = %q, want it to contain %q", got, want)
		}
	}
}

// Without a resolver the version is passed through, whatever is allowed, so the
// management lib decides as before and nothing is relaxed.
func TestResolveWithoutResolver(t *testing.T) {
	prev := SetResolver(nil)

	t.Cleanup(func() { SetResolver(prev) })
	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "true")

	if got := Resolve("8.9.9.9", fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.9.9.9"}) {
		t.Fatalf("Resolve without a resolver = %+v, want the version unchanged", got)
	}
}

func TestResolveUsesInstalledResolver(t *testing.T) {
	prev := SetResolver(NewResolver(testSchemaMap("8.1.2")))

	t.Cleanup(func() { SetResolver(prev) })
	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

	if got := Resolve("8.1.3.0", fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.1.2", FellBack: true}) {
		t.Fatalf("Resolve = %+v, want a fallback to 8.1.2", got)
	}

	SetResolver(NewResolver(testSchemaMap("8.1.2", "8.1.3")))

	if got := Resolve("8.1.3.0", fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.1.3.0"}) {
		t.Fatalf("Resolve after the swap = %+v, want the version unchanged", got)
	}
}

// Resolve reads both switches itself: the policy's fallback field and the operator's
// setting for versions without a schema.
func TestResolveReadsPolicyAndOperatorSetting(t *testing.T) {
	prev := SetResolver(NewResolver(testSchemaMap("8.1.2")))

	t.Cleanup(func() { SetResolver(prev) })

	const version = "8.1.3.0"

	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

	if got := Resolve(version, nil); got != (SchemaResolution{SchemaVersion: version}) {
		t.Fatalf("Resolve with nothing allowed = %+v, want the version unchanged", got)
	}

	if got := Resolve(version, fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.1.2", FellBack: true}) {
		t.Fatalf("Resolve with the fallback allowed = %+v, want a fallback to 8.1.2", got)
	}

	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "true")

	if got := Resolve(version, nil); got != (SchemaResolution{Skip: true}) {
		t.Fatalf("Resolve with the operator setting on = %+v, want a skip", got)
	}
}
