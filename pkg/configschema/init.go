package configschema

import (
	"fmt"
	"maps"
	"slices"

	"github.com/go-logr/logr"

	"github.com/aerospike/aerospike-management-lib/asconfig"
)

// DirEnvVar names a directory of extra config schemas read once at startup,
// normally a volume the chart's schema image init containers fill.
const DirEnvVar = "AEROSPIKE_CONFIG_SCHEMA_DIR"

// Init loads the embedded schemas and the schemas in dir, hands them to the management
// lib and installs the version resolver. An empty dir means embedded schemas only. Call
// it once, before the webhook serves: nothing is read from disk after this, so admission
// never waits on I/O.
//
// A schema from dir applies only to the server image tag in its file name. A missing or
// unreadable dir fails Init; a bad file inside it is logged and skipped.
func Init(log logr.Logger, dir string) error {
	schemaMap, err := NewSchemaMap()
	if err != nil {
		return fmt.Errorf("load embedded config schemas: %w", err)
	}

	var (
		libKeys      map[string]string
		imageSchemas map[string]imageSchema
	)

	if dir != "" {
		if libKeys, imageSchemas, err = loadDir(log, dir); err != nil {
			return err
		}
	}

	asconfig.InitFromMap(log, schemaMap)

	for key, s := range imageSchemas {
		if err := asconfig.AddSchema(key, s.version, s.schema); err != nil {
			return fmt.Errorf("add config schema %s: %w", key, err)
		}
	}

	SetResolver(NewResolver(schemaMap, libKeys))
	versions := sortedVersions(schemaMap)

	log.Info("Config schemas ready", "versions", versions, "imageTags", slices.Sorted(maps.Keys(libKeys)), "dir", dir)

	return nil
}

func sortedVersions(schemaMap SchemaMap) []string {
	versions := make([]string, 0, len(schemaMap))
	for v := range schemaMap {
		versions = append(versions, v)
	}

	sortVersions(versions)

	return versions
}
