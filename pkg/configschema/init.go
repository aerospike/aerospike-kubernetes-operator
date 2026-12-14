package configschema

import (
	"fmt"

	"github.com/go-logr/logr"

	"github.com/aerospike/aerospike-management-lib/asconfig"
)

// Init loads the embedded config schemas, hands them to the management lib and installs
// the version resolver. Call it once, before the webhook serves.
func Init(log logr.Logger) error {
	schemaMap, err := NewSchemaMap()
	if err != nil {
		return fmt.Errorf("load embedded config schemas: %w", err)
	}

	asconfig.InitFromMap(log, schemaMap)
	SetResolver(NewResolver(schemaMap))

	log.Info("Config schemas ready", "versions", sortedVersions(schemaMap))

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
