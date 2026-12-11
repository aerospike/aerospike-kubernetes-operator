package configschema

import (
	"testing"

	"github.com/go-logr/logr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	"github.com/aerospike/aerospike-management-lib/asconfig"
)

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

	if err = Init(logr.Discard()); err != nil {
		t.Fatal(err)
	}

	supported, err := asconfig.IsSupportedVersion(latest + ".0")
	if err != nil || !supported {
		t.Fatalf("lib does not know %s after Init: %v, %v", latest, supported, err)
	}

	if got := Resolve(latest+".0", nil); got != (SchemaResolution{SchemaVersion: latest + ".0"}) {
		t.Fatalf("Resolve(%s.0) = %+v, want the version unchanged", latest, got)
	}

	// A minor far above any embedded schema of the same major.
	major, _ := majorOf(latest)
	later := major + ".999.0"

	got := Resolve(later, fallbackPolicy())
	if got != (SchemaResolution{SchemaVersion: latest, FellBack: true}) {
		t.Fatalf("Resolve(%s) = %+v, want a fallback to %s", later, got, latest)
	}

	if _, err = asconfig.GetDynamic(got.SchemaVersion); err != nil {
		t.Fatalf("lib cannot use the chosen schema version %q: %v", got.SchemaVersion, err)
	}

	// With nothing allowed the version is left to the lib, which does not know it.
	if got = Resolve(later, nil); got != (SchemaResolution{SchemaVersion: later}) {
		t.Fatalf("Resolve(%s) with nothing allowed = %+v, want the version unchanged", later, got)
	}

	if supported, _ = asconfig.IsSupportedVersion(later); supported {
		t.Fatalf("lib knows %s, want it unsupported", later)
	}
}
