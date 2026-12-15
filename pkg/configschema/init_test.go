package configschema

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-management-lib/asconfig"
)

func TestOptionsFromEnv(t *testing.T) {
	tests := []struct {
		name string
		dir  string
		want string
	}{
		{name: "unset means embedded schemas only"},
		{name: "dir is passed through", dir: "/etc/aerospike/schemas", want: "/etc/aerospike/schemas"},
		{name: "surrounding spaces are dropped", dir: " /etc/aerospike/schemas ", want: "/etc/aerospike/schemas"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(DirEnvVar, tc.dir)

			if opts := OptionsFromEnv(); opts.Dir != tc.want {
				t.Fatalf("OptionsFromEnv = %+v, want Dir %q", opts, tc.want)
			}
		})
	}
}

// Init hands the embedded schemas to the management lib and installs a resolver over
// the same versions, so a version the lib knows resolves to itself and a later one
// resolves to it when a cluster allows the fallback.
func TestInitLoadsEmbeddedSchemasIntoLibAndResolver(t *testing.T) {
	prev := SetResolver(nil)

	t.Cleanup(func() { SetResolver(prev) })
	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

	embedded, err := NewSchemaMap()
	if err != nil {
		t.Fatal(err)
	}

	versions := sortedVersions(embedded)
	if len(versions) == 0 {
		t.Fatal("no embedded config schemas")
	}

	latest := versions[len(versions)-1]

	if err = Init(logr.Discard(), Options{}); err != nil {
		t.Fatal(err)
	}

	supported, err := asconfig.IsSupportedVersion(latest + ".0")
	if err != nil || !supported {
		t.Fatalf("lib does not know %s after Init: %v, %v", latest, supported, err)
	}

	if got := resolveTag(latest+".0", nil); got != (SchemaResolution{SchemaVersion: latest + ".0"}) {
		t.Fatalf("Resolve(%s.0) = %+v, want the version unchanged", latest, got)
	}

	// A minor far above any embedded schema of the same major.
	major, _ := majorOf(latest)
	later := major + ".999.0"

	got := resolveTag(later, fallbackPolicy())
	if got != (SchemaResolution{SchemaVersion: latest, FellBack: true}) {
		t.Fatalf("Resolve(%s) = %+v, want a fallback to %s", later, got, latest)
	}

	if _, err = asconfig.GetDynamic(got.SchemaVersion); err != nil {
		t.Fatalf("lib cannot use the chosen schema version %q: %v", got.SchemaVersion, err)
	}

	// With nothing allowed the version is left to the lib, which does not know it.
	if got = resolveTag(later, nil); got != (SchemaResolution{SchemaVersion: later}) {
		t.Fatalf("Resolve(%s) with nothing allowed = %+v, want the version unchanged", later, got)
	}

	if supported, _ = asconfig.IsSupportedVersion(later); supported {
		t.Fatalf("lib knows %s, want it unsupported", later)
	}
}

// Init loads two builds of one server version from the directory, side by side, into
// the management lib and the resolver. Each build is validated against its own schema,
// and a third build of the same version gets neither.
func TestInitLoadsImageBuildsIntoLibAndResolver(t *testing.T) {
	prev := SetResolver(nil)

	t.Cleanup(func() { SetResolver(prev) })
	t.Setenv(asdbv1.AllowUnvalidatedVersionsEnvVar, "")

	embedded, err := NewSchemaMap()
	if err != nil {
		t.Fatal(err)
	}

	const (
		version = "99.1.0.0"
		older   = version + "-17-gaaaaaaa"
		newer   = version + "-42-gbbbbbbb"
		other   = version + "-50-gccccccc"
		// A parameter only the newer build's schema has.
		newParameter = "dev-build-parameter"
	)

	dir := t.TempDir()
	writeFile(t, dir, legacyFile(older), embedded["8.2.0"])
	writeFile(t, dir, legacyFile(newer), withServiceParameter(t, embedded["8.2.0"], newParameter))

	if err = Init(logr.Discard(), Options{Dir: dir}); err != nil {
		t.Fatal(err)
	}

	for _, build := range []string{older, newer} {
		got := Resolve(serverImage(build), version, fallbackPolicy())
		if got != (SchemaResolution{SchemaVersion: build, FromImage: true}) {
			t.Fatalf("Resolve(%s) = %+v, want its own image schema", build, got)
		}
	}

	// The lib's upgrade check accepts a move between the two builds.
	if err = asconfig.IsValidUpgrade(older, newer); err != nil {
		t.Fatalf("IsValidUpgrade(%s, %s) = %v", older, newer, err)
	}

	conf := testConfig()
	conf["service"].(map[string]interface{})[newParameter] = true

	if ok, _ := isValid(t, conf, newer); !ok {
		t.Fatalf("config with %s rejected against the %s schema", newParameter, newer)
	}

	if ok, _ := isValid(t, conf, older); ok {
		t.Fatalf("config with %s accepted against the %s schema", newParameter, older)
	}

	// A build without an image gets no image schema, even with the fallback allowed.
	if got := Resolve(serverImage(other), version, fallbackPolicy()); got != (SchemaResolution{SchemaVersion: version}) {
		t.Fatalf("Resolve(%s) = %+v, want the version unchanged", other, got)
	}

	if supported, _ := asconfig.IsSupportedVersion(version); supported {
		t.Fatalf("lib knows %s, want it unsupported", version)
	}
}

// withServiceParameter returns a legacy schema with a boolean parameter added to the
// service section, which is what a schema-only dev build publishes.
func withServiceParameter(t *testing.T, schema, parameter string) string {
	t.Helper()

	// The schema has ranges up to the uint64 maximum, which a float64 cannot hold.
	var m map[string]interface{}

	decoder := json.NewDecoder(strings.NewReader(schema))
	decoder.UseNumber()

	if err := decoder.Decode(&m); err != nil {
		t.Fatal(err)
	}

	service := m["properties"].(map[string]interface{})["service"].(map[string]interface{})
	service["properties"].(map[string]interface{})[parameter] = map[string]interface{}{
		"type": "boolean", "default": false, "dynamic": true, "enterpriseOnly": false,
	}

	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

func testConfig() map[string]interface{} {
	return map[string]interface{}{
		"service": map[string]interface{}{"cluster-name": "test", "proto-fd-max": 15000},
		"network": map[string]interface{}{
			"service":   map[string]interface{}{"port": 3000},
			"heartbeat": map[string]interface{}{"mode": "mesh", "port": 3002},
			"fabric":    map[string]interface{}{"port": 3001},
		},
		"namespaces": []interface{}{
			map[string]interface{}{
				"name":               "test",
				"replication-factor": 2,
				"storage-engine":     map[string]interface{}{"type": "memory", "data-size": 1073741824},
			},
		},
	}
}

func isValid(t *testing.T, conf map[string]interface{}, version string) (bool, []*asconfig.ValidationErr) {
	t.Helper()

	asConf, err := asconfig.NewMapAsConfig(logr.Discard(), conf)
	if err != nil {
		t.Fatal(err)
	}

	ok, validationErrs, _ := asConf.IsValid(logr.Discard(), version)

	return ok, validationErrs
}

func TestInitFailsOnMissingDir(t *testing.T) {
	prev := SetResolver(nil)

	t.Cleanup(func() { SetResolver(prev) })

	if err := Init(logr.Discard(), Options{Dir: filepath.Join(t.TempDir(), "absent")}); err == nil {
		t.Fatal("Init with a missing directory returned no error")
	}
}
