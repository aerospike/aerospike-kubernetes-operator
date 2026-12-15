package configschema

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/go-logr/logr"

	"github.com/aerospike/aerospike-management-lib/asconfig"
)

// DirEnvVar names a directory of extra config schemas read once at startup,
// normally a volume the chart's schema image init containers fill.
const DirEnvVar = "AEROSPIKE_CONFIG_SCHEMA_DIR"

// Options controls which config schemas the operator loads.
type Options struct {
	// Dir is a directory of extra schema files. Empty means embedded schemas only.
	Dir string
}

// OptionsFromEnv reads Options from DirEnvVar.
func OptionsFromEnv() Options {
	return Options{Dir: strings.TrimSpace(os.Getenv(DirEnvVar))}
}

// Init loads the embedded schemas and the schemas in opts.Dir, hands them to the
// management lib and installs the version resolver. Call it once, before the webhook
// serves: nothing is read from disk after this, so admission never waits on I/O.
//
// The lib holds an embedded schema under its a.b.c and a schema from opts.Dir under its
// server build, and looks a version up by its exact string first, so a schema from the
// directory applies only to its own build. A missing or unreadable opts.Dir fails Init.
// A bad file inside it is logged and skipped.
func Init(log logr.Logger, opts Options) error {
	schemaMap, err := NewSchemaMap()
	if err != nil {
		return fmt.Errorf("load embedded config schemas: %w", err)
	}

	var imageSchemas map[string]string

	if opts.Dir != "" {
		if imageSchemas, err = loadDir(log, opts.Dir); err != nil {
			return err
		}
	}

	// Builds are w.x.y.z and embedded versions a.b.c, so the keys never collide.
	libSchemas := maps.Clone(schemaMap)
	maps.Copy(libSchemas, imageSchemas)

	imageBuilds := slices.Sorted(maps.Keys(imageSchemas))

	asconfig.InitFromMap(log, libSchemas)
	SetResolver(NewResolver(schemaMap, imageBuilds))

	log.Info("Config schemas ready", "versions", sortedVersions(schemaMap), "imageBuilds", imageBuilds,
		"dir", opts.Dir)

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
