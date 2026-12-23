package configschema

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
)

// schemaWithMarker returns a legacy schema whose content identifies the file it came from.
func schemaWithMarker(marker string) string {
	return `{"type":"object","description":"` + marker + `","properties":{"namespaces":{"type":"array"}}}`
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func legacyFile(tag string) string {
	return schemaFilePrefix + tag + legacySuffix
}

// loaded runs loadDir on dir and returns the schemas it found keyed by server image tag.
func loaded(t *testing.T, dir string) map[string]string {
	t.Helper()

	libKeys, schemas, err := loadDir(logr.Discard(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(libKeys) != len(schemas) {
		t.Fatalf("loadDir returned %d lib keys and %d schemas", len(libKeys), len(schemas))
	}

	byTag := make(map[string]string, len(libKeys))
	for tag, libKey := range libKeys {
		byTag[tag] = schemas[libKey].schema
	}

	return byTag
}

// The Ubuntu and UBI images of one build carry different timestamps, so a config schema
// image holds a file for each. Each loads under its own full tag, next to another
// build's, and the native files are ignored.
func TestLoadDirKeysLegacyFilesByTag(t *testing.T) {
	const (
		ubuntu = "SERVER-3024-x-8.3.0.0-44-gd45194da8-1_20261217T112116Z"
		ubi    = "SERVER-3024-x-8.3.0.0-44-gd45194da8-1_20261217T112030Z"
		other  = "8.3.0.0-6_20261201T052354Z"
	)

	dir := t.TempDir()
	writeFile(t, dir, legacyFile(ubuntu), schemaWithMarker("ubuntu"))
	writeFile(t, dir, legacyFile(ubi), schemaWithMarker("ubi"))
	writeFile(t, dir, legacyFile(other), schemaWithMarker("other"))
	writeFile(t, dir, schemaFilePrefix+ubuntu+nativeSuffix, "not read")
	writeFile(t, dir, schemaFilePrefix+ubi+nativeSuffix, "not read")

	libKeys, schemas, err := loadDir(logr.Discard(), dir)
	if err != nil {
		t.Fatal(err)
	}

	// The key is opaque; the server version goes to the lib on its own.
	if got := libKeys[ubuntu]; got != imageKeyPrefix+ubuntu {
		t.Fatalf("lib key of %s = %q", ubuntu, got)
	}

	if got := schemas[imageKeyPrefix+ubuntu].version; got != "8.3.0.0" {
		t.Fatalf("server version of %s = %q, want 8.3.0.0", ubuntu, got)
	}

	got := loaded(t, dir)
	want := map[string]string{
		ubuntu: schemaWithMarker("ubuntu"),
		ubi:    schemaWithMarker("ubi"),
		other:  schemaWithMarker("other"),
	}

	if len(got) != len(want) {
		t.Fatalf("loadDir = %v, want tags %v", keysOf(got), keysOf(want))
	}

	for tag, content := range want {
		if got[tag] != content {
			t.Errorf("schema for %s = %q, want %q", tag, got[tag], content)
		}
	}
}

func TestLoadDirSkipsUnusableFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, legacyFile("8.3.0.0-17_20261217T112116Z"), "{not json")
	// The names the previous image layout and aerospike/schemas use carry no tag.
	writeFile(t, dir, "8.3.0.json", schemaWithMarker("no tag"))
	writeFile(t, dir, "aerospike_config_schema_legacy.json", schemaWithMarker("no tag"))
	// A tag holds a server version.
	writeFile(t, dir, legacyFile("latest"), schemaWithMarker("no version"))
	// Below the operator's supported floor.
	writeFile(t, dir, legacyFile("5.7.0.0_20261217T112116Z"), schemaWithMarker("too old"))
	writeFile(t, dir, "."+legacyFile("8.3.0.0_20261217T112116Z"), schemaWithMarker("hidden"))

	if err := os.Mkdir(filepath.Join(dir, legacyFile("8.3.0.1_20261217T112116Z")), 0o700); err != nil {
		t.Fatal(err)
	}

	if got := loaded(t, dir); len(got) != 0 {
		t.Fatalf("loadDir = tags %v, want none", keysOf(got))
	}
}

// A ConfigMap volume holds its keys as symlinks into a hidden, timestamped directory.
func TestLoadDirFollowsConfigMapSymlinks(t *testing.T) {
	const tag = "8.3.0.0-17-gaaaaaaa_20261217T112116Z"

	dir := t.TempDir()
	data := filepath.Join(dir, "..2026_12_15_10_00_00.000000001")
	name := legacyFile(tag)

	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}

	writeFile(t, data, name, schemaWithMarker("configmap"))

	if err := os.Symlink(filepath.Base(data), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}

	if got := loaded(t, dir); got[tag] != schemaWithMarker("configmap") || len(got) != 1 {
		t.Fatalf("loadDir = %v, want the ConfigMap's one tag", got)
	}
}

func TestLoadDirMissingDir(t *testing.T) {
	if _, _, err := loadDir(logr.Discard(), filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("loadDir with a missing directory returned no error")
	}
}

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}
