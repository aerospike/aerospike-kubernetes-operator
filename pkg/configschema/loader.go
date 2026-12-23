package configschema

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-logr/logr"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	lib "github.com/aerospike/aerospike-management-lib"
)

// A config schema image names each schema file after the full tag of one server image,
// timestamp included: aerospike_config_schema_<tag>_legacy.json, in the format the
// management lib validates against, and aerospike_config_schema_<tag>_native.json, in the
// server's own format, which this operator does not use. The Ubuntu and UBI images of one
// build carry different timestamps, so a schema image holds a file for each.
const (
	schemaFilePrefix = "aerospike_config_schema_"
	legacySuffix     = "_legacy.json"
	nativeSuffix     = "_native.json"
)

// imageKeyPrefix starts the management lib's key for a server image tag's schema. A Docker
// tag never holds ":", so the key never equals a server version or an embedded schema's
// key. The lib does not parse the key: the server version is passed to it separately.
const imageKeyPrefix = "image:"

// imageSchema is a config schema from dir and the server version it is for.
type imageSchema struct {
	version string
	schema  string
}

// loadDir reads the legacy config schemas in dir. It returns the lib key of each server
// image tag it found a schema for, and the schemas keyed by those lib keys.
//
// A file that cannot be used is logged and skipped. Symlinks are followed, so a
// ConfigMap mounted at dir works too.
func loadDir(log logr.Logger, dir string) (libKeys map[string]string, schemas map[string]imageSchema, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("read config schema directory %s: %w", dir, err)
	}

	libKeys = make(map[string]string)
	schemas = make(map[string]imageSchema)

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, nativeSuffix) {
			continue
		}

		path := filepath.Join(dir, name)

		tag, ok := strings.CutPrefix(name, schemaFilePrefix)
		tag, isLegacy := strings.CutSuffix(tag, legacySuffix)

		if !ok || !isLegacy {
			log.Info("Skipping file, want aerospike_config_schema_<server image tag>_legacy.json", "file", path)
			continue
		}

		// The same rule that reads the version from a cluster's server image.
		version, err := asdbv1.GetImageVersion("schema:" + tag)
		if err != nil {
			log.Error(err, "Skipping config schema file", "file", path)
			continue
		}

		if cmp, err := lib.CompareVersions(version, minSupportedVersion); err != nil || cmp < 0 {
			continue
		}

		data, err := os.ReadFile(filepath.Clean(path))
		if err == nil && !json.Valid(data) {
			err = errors.New("not valid JSON")
		}

		if err != nil {
			log.Error(err, "Skipping config schema file", "file", path)
			continue
		}

		libKey := imageKeyPrefix + tag
		libKeys[tag] = libKey
		schemas[libKey] = imageSchema{version: version, schema: string(data)}

		log.Info("Loaded config schema from directory", "tag", tag, "file", path)
	}

	return libKeys, schemas, nil
}
