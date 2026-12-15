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

// serverImage returns a server image whose tag is version.
func serverImage(version string) string {
	return "aerospike/aerospike-server-enterprise:" + version
}

// resolveTag resolves a cluster whose server image tag is version.
func resolveTag(version string, policy *asdbv1.ValidationPolicySpec) SchemaResolution {
	return Resolve(serverImage(version), version, policy)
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

	resolver := NewResolver(schemas, nil)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolver.Resolve(serverImage(tc.version), tc.version, tc.fallback, tc.unvalidated); got != tc.want {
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

	if got := resolveTag("8.9.9.9", fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.9.9.9"}) {
		t.Fatalf("Resolve without a resolver = %+v, want the version unchanged", got)
	}
}

func TestResolveUsesInstalledResolver(t *testing.T) {
	prev := SetResolver(NewResolver(testSchemaMap("8.1.2"), nil))

	t.Cleanup(func() { SetResolver(prev) })
	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

	if got := resolveTag("8.1.3.0", fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.1.2", FellBack: true}) {
		t.Fatalf("Resolve = %+v, want a fallback to 8.1.2", got)
	}

	SetResolver(NewResolver(testSchemaMap("8.1.2", "8.1.3"), nil))

	if got := resolveTag("8.1.3.0", fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.1.3.0"}) {
		t.Fatalf("Resolve after the swap = %+v, want the version unchanged", got)
	}
}

// Resolve reads both switches itself: the policy's fallback field and the operator's
// setting for versions without a schema.
func TestResolveReadsPolicyAndOperatorSetting(t *testing.T) {
	prev := SetResolver(NewResolver(testSchemaMap("8.1.2"), nil))

	t.Cleanup(func() { SetResolver(prev) })

	const version = "8.1.3.0"

	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

	if got := resolveTag(version, nil); got != (SchemaResolution{SchemaVersion: version}) {
		t.Fatalf("Resolve with nothing allowed = %+v, want the version unchanged", got)
	}

	if got := resolveTag(version, fallbackPolicy()); got != (SchemaResolution{SchemaVersion: "8.1.2", FellBack: true}) {
		t.Fatalf("Resolve with the fallback allowed = %+v, want a fallback to 8.1.2", got)
	}

	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "true")

	if got := resolveTag(version, nil); got != (SchemaResolution{Skip: true}) {
		t.Fatalf("Resolve with the operator setting on = %+v, want a skip", got)
	}
}

func TestImageBuild(t *testing.T) {
	tests := []struct {
		image, version, want string
	}{
		// Server CI's dev image tag: <branch>-<build>_<timestamp>.
		{
			image: "artifact.aerospike.io/database-docker-dev-local/aerospike-server:" +
				"SERVER-123-x-8.3.0.0-17-gcac8d417d_20261215T101010Z",
			version: "8.3.0.0", want: "8.3.0.0-17-gcac8d417d",
		},
		// A release line's build: <build>_<timestamp>.
		{image: "aerospike-server:8.3.0.0-88_20261215T101010Z", version: "8.3.0.0", want: "8.3.0.0-88"},
		{
			image:   "aerospike/aerospike-server-enterprise:8.3.0.0-17-gcac8d417d",
			version: "8.3.0.0", want: "8.3.0.0-17-gcac8d417d",
		},
		// Release tags, with and without a Docker Hub revision.
		{image: "aerospike/aerospike-server-enterprise:8.2.1.1", version: "8.2.1.1", want: "8.2.1.1"},
		{image: "aerospike/aerospike-server-enterprise:8.2.1.1_1", version: "8.2.1.1", want: "8.2.1.1"},
		// A branch name that holds the same version: the last one is the build.
		{
			image:   "aerospike-server:preview-8.3.0.0-redis-8.3.0.0-5-gaaaaaaa_20261215T101010Z",
			version: "8.3.0.0", want: "8.3.0.0-5-gaaaaaaa",
		},
		{image: "aerospike-server:8.3.0.0", version: "", want: ""},
		{image: "aerospike-server:latest", version: "8.3.0.0", want: ""},
	}

	for _, tc := range tests {
		if got := ImageBuild(tc.image, tc.version); got != tc.want {
			t.Errorf("ImageBuild(%q, %q) = %q, want %q", tc.image, tc.version, got, tc.want)
		}
	}
}

// A config schema image's schema applies to its own build only. Every other build goes
// through the built-in schema, the fallback and the operator setting, exactly as without
// images: no other build's image stands in.
func TestResolverImageBuilds(t *testing.T) {
	resolver := NewResolver(
		testSchemaMap("8.1.2", "8.2.0", "8.2.1"),
		[]string{"8.2.1.0-97-gd676a6e0e", "8.3.0.0-17-gaaaaaaa", "8.3.0.0-42-gbbbbbbb", "8.3.1.0"},
	)

	fromImage := func(build string) SchemaResolution {
		return SchemaResolution{SchemaVersion: build, FromImage: true}
	}

	tests := []struct {
		name        string
		tag         string
		version     string
		want        SchemaResolution
		fallback    bool
		unvalidated bool
	}{
		{
			name: "dev build with its own image", tag: "8.3.0.0-17-gaaaaaaa", version: "8.3.0.0",
			want: fromImage("8.3.0.0-17-gaaaaaaa"),
		},
		{
			name: "second build of the same version with its own image", tag: "8.3.0.0-42-gbbbbbbb", version: "8.3.0.0",
			want: fromImage("8.3.0.0-42-gbbbbbbb"),
		},
		{
			name: "CI tag of a build with an image", tag: "SERVER-1-8.3.0.0-42-gbbbbbbb_20261215T101010Z", version: "8.3.0.0",
			want: fromImage("8.3.0.0-42-gbbbbbbb"),
		},
		{
			name: "image wins over the built-in schema for its own build", tag: "8.2.1.0-97-gd676a6e0e", version: "8.2.1.0",
			want: fromImage("8.2.1.0-97-gd676a6e0e"),
		},
		{
			name: "other builds of a built-in minor keep the built-in schema", tag: "8.2.1.1", version: "8.2.1.1",
			want: SchemaResolution{SchemaVersion: "8.2.1.1"},
		},
		{
			name: "build without an image is left to the lib", tag: "8.3.0.0-50-gccccccc", version: "8.3.0.0",
			want: SchemaResolution{SchemaVersion: "8.3.0.0"},
		},
		{
			name: "mutable tag without a build is left to the lib", tag: "8.3.0.0", version: "8.3.0.0",
			want: SchemaResolution{SchemaVersion: "8.3.0.0"},
		},
		{
			name: "fallback never reaches an image build", tag: "8.3.0.0-50-gccccccc", version: "8.3.0.0",
			fallback: true, want: SchemaResolution{SchemaVersion: "8.3.0.0"},
		},
		{
			name: "fallback to a built-in schema for a build without an image", tag: "8.2.2.0-3-gddddddd", version: "8.2.2.0",
			fallback: true, want: SchemaResolution{SchemaVersion: "8.2.1", FellBack: true},
		},
		{
			name: "operator setting skips a build without an image", tag: "8.3.0.0-50-gccccccc", version: "8.3.0.0",
			unvalidated: true, want: SchemaResolution{Skip: true},
		},
		// An image for the bare build 8.3.1.0 must not reach the build 8.3.1.0-5, whose
		// version is spelled the same: the lib is given the a.b.c instead.
		{
			name: "bare image build does not stand in for another build", tag: "8.3.1.0-5-geeeeeee", version: "8.3.1.0",
			want: SchemaResolution{SchemaVersion: "8.3.1"},
		},
		{
			name: "bare image build applies to its own tag", tag: "8.3.1.0", version: "8.3.1.0",
			want: fromImage("8.3.1.0"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolver.Resolve(serverImage(tc.tag), tc.version, tc.fallback, tc.unvalidated)
			if got != tc.want {
				t.Fatalf("Resolve(%q) = %+v, want %+v", tc.tag, got, tc.want)
			}
		})
	}
}
