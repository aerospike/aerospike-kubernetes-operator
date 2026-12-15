package configschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-logr/logr"

	lib "github.com/aerospike/aerospike-management-lib"
	"github.com/aerospike/aerospike-management-lib/asconfig"
)

// A config schema image names its files after the server build they are for:
// aerospike_config_schema_<build>_legacy.json, in the format the management lib
// validates against, and aerospike_config_schema_<build>_native.json, in the server's
// own format, which this operator does not use.
const (
	schemaFilePrefix = "aerospike_config_schema_"
	legacySuffix     = "_legacy.json"
	nativeSuffix     = "_native.json"
)

// buildRe is the shape of a server build: w.x.y.z, optionally followed by a package
// build number or a git descriptor, as in 8.3.0.0-88 or 8.3.0.0-17-gcac8d417d.
var buildRe = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

var errNotSchemaFile = errors.New(
	"not a config schema file name, want aerospike_config_schema_<build>_legacy.json")

// loadDir reads the config schemas in dir and returns them keyed by server build.
//
// It reads the legacy files a config schema image provides and ignores their native
// counterparts. A schema applies only to the build named in its file name. A file that
// cannot be used is logged and skipped, so a bad file costs only its own build. Symlinks
// are followed, so a ConfigMap mounted at dir works too.
func loadDir(log logr.Logger, dir string) (map[string]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read config schema directory %s: %w", dir, err)
	}

	schemas := make(map[string]string)

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, nativeSuffix) {
			continue
		}

		path := filepath.Join(dir, name)

		build, content, err := readSchemaFile(path)
		if err != nil {
			log.Error(err, "Skipping config schema file", "file", path)
			continue
		}

		if build == "" {
			continue
		}

		schemas[build] = content

		log.Info("Loaded config schema from directory", "build", build, "file", path)
	}

	return schemas, nil
}

// readSchemaFile reads one legacy schema file and returns the build it is for. It
// returns an empty build and no error for an entry to ignore silently: one that is not
// a regular file, or a build below the supported floor.
func readSchemaFile(path string) (build, content string, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", "", err
	}

	if !info.Mode().IsRegular() {
		return "", "", nil
	}

	build, ok := buildFromFileName(filepath.Base(path))
	if !ok {
		return "", "", errNotSchemaFile
	}

	base, err := asconfig.BaseVersion(build)
	if err != nil {
		return "", "", err
	}

	if cmp, cmpErr := lib.CompareVersions(base, minSupportedVersion); cmpErr != nil || cmp < 0 {
		return "", "", nil
	}

	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", "", err
	}

	if !json.Valid(data) {
		return "", "", errors.New("not valid JSON")
	}

	return build, string(data), nil
}

// buildFromFileName returns the server build in a legacy schema file name.
func buildFromFileName(name string) (string, bool) {
	if !strings.HasPrefix(name, schemaFilePrefix) || !strings.HasSuffix(name, legacySuffix) {
		return "", false
	}

	build := strings.TrimSuffix(strings.TrimPrefix(name, schemaFilePrefix), legacySuffix)

	return build, buildRe.MatchString(build)
}
