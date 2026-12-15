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

func legacyFile(build string) string {
	return schemaFilePrefix + build + legacySuffix
}

// Two builds of the same server version load side by side, each under its own build,
// and the native files next to them are ignored.
func TestLoadDirKeysLegacyFilesByBuild(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, legacyFile("8.3.0.0-17-gaaaaaaa"), schemaWithMarker("17"))
	writeFile(t, dir, legacyFile("8.3.0.0-42-gbbbbbbb"), schemaWithMarker("42"))
	writeFile(t, dir, schemaFilePrefix+"8.3.0.0-17-gaaaaaaa"+nativeSuffix, "not read")

	got, err := loadDir(logr.Discard(), dir)
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"8.3.0.0-17-gaaaaaaa": schemaWithMarker("17"),
		"8.3.0.0-42-gbbbbbbb": schemaWithMarker("42"),
	}

	if len(got) != len(want) {
		t.Fatalf("loadDir = %v, want builds %v", keysOf(got), keysOf(want))
	}

	for build, content := range want {
		if got[build] != content {
			t.Errorf("schema for %s = %q, want %q", build, got[build], content)
		}
	}
}

func TestLoadDirSkipsUnusableFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, legacyFile("8.3.0.0-17-gaaaaaaa"), "{not json")
	// The names the previous image layout and aerospike/schemas use carry no build.
	writeFile(t, dir, "8.3.0.json", schemaWithMarker("no build"))
	writeFile(t, dir, "aerospike_config_schema_legacy.json", schemaWithMarker("no build"))
	// A build is w.x.y.z.
	writeFile(t, dir, legacyFile("8.3.0"), schemaWithMarker("three fields"))
	// Below the operator's supported floor.
	writeFile(t, dir, legacyFile("5.7.0.0"), schemaWithMarker("too old"))
	writeFile(t, dir, "."+legacyFile("8.3.0.0"), schemaWithMarker("hidden"))

	if err := os.Mkdir(filepath.Join(dir, legacyFile("8.3.0.1")), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := loadDir(logr.Discard(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 0 {
		t.Fatalf("loadDir = builds %v, want none", keysOf(got))
	}
}

// A ConfigMap volume holds its keys as symlinks into a hidden, timestamped directory.
func TestLoadDirFollowsConfigMapSymlinks(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "..2026_12_15_10_00_00.000000001")
	name := legacyFile("8.3.0.0-17-gaaaaaaa")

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

	got, err := loadDir(logr.Discard(), dir)
	if err != nil {
		t.Fatal(err)
	}

	if got["8.3.0.0-17-gaaaaaaa"] != schemaWithMarker("configmap") || len(got) != 1 {
		t.Fatalf("loadDir = %v, want the ConfigMap's one build", got)
	}
}

func TestLoadDirMissingDir(t *testing.T) {
	if _, err := loadDir(logr.Discard(), filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("loadDir with a missing directory returned no error")
	}
}

func TestBuildFromFileName(t *testing.T) {
	tests := []struct {
		name  string
		build string
		ok    bool
	}{
		{name: "aerospike_config_schema_8.3.0.0-17-gcac8d417d_legacy.json", build: "8.3.0.0-17-gcac8d417d", ok: true},
		{name: "aerospike_config_schema_8.3.0.0-88_legacy.json", build: "8.3.0.0-88", ok: true},
		{
			name:  "aerospike_config_schema_8.1.3.0-888-g0123456789-12_legacy.json",
			build: "8.1.3.0-888-g0123456789-12", ok: true,
		},
		{name: "aerospike_config_schema_8.2.1.1_legacy.json", build: "8.2.1.1", ok: true},
		{name: "aerospike_config_schema_8.3.0.0-17-gcac8d417d_native.json"},
		{name: "aerospike_config_schema_8.3.0_legacy.json"},
		{name: "aerospike_config_schema_legacy.json"},
		{name: "aerospike_config_schema_8.3.0.0_x_legacy.json"},
		{name: "8.3.0.0-17-gcac8d417d.json"},
	}

	for _, tc := range tests {
		build, ok := buildFromFileName(tc.name)
		if ok != tc.ok || (ok && build != tc.build) {
			t.Errorf("buildFromFileName(%q) = (%q, %v), want (%q, %v)", tc.name, build, ok, tc.build, tc.ok)
		}
	}
}

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}

	return keys
}
