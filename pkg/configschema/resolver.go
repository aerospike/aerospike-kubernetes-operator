package configschema

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	lib "github.com/aerospike/aerospike-management-lib"
	"github.com/aerospike/aerospike-management-lib/asconfig"
)

// FallbackField is the AerospikeCluster field that allows the fallback for a cluster.
const FallbackField = "spec.validationPolicy.allowConfigSchemaFallback"

// SchemaResolution says which config schema, if any, checks a server version.
type SchemaResolution struct {
	// SchemaVersion is the version to pass to the management lib's schema functions:
	// the server version itself, or with a fallback a lower minor version of the same
	// major. It is empty when Skip is set.
	SchemaVersion string
	// FellBack reports that a lower minor version's schema stands in.
	FellBack bool
	// Skip reports that the version runs without a config schema.
	Skip bool
}

// Resolver picks the config schema that checks an Aerospike server version.
//
// A server version is a.b.c.d: epoch, major, minor and patch. A config schema belongs to
// a minor version, a.b.c, and every patch of that minor uses it; the management lib
// looks a schema up by that a.b.c.
type Resolver struct {
	versions map[string]struct{}
	// byMajor maps a major version, "a.b", to its schema versions, sorted ascending.
	byMajor map[string][]string
}

// NewResolver builds a Resolver over the versions in schemas.
func NewResolver(schemas SchemaMap) *Resolver {
	r := &Resolver{
		versions: make(map[string]struct{}, len(schemas)),
		byMajor:  make(map[string][]string),
	}

	for version := range schemas {
		r.versions[version] = struct{}{}

		if major, ok := majorOf(version); ok {
			r.byMajor[major] = append(r.byMajor[major], version)
		}
	}

	for _, line := range r.byMajor {
		sortVersions(line)
	}

	return r
}

// sortVersions sorts a.b.c versions in ascending version order.
func sortVersions(versions []string) {
	sort.Slice(versions, func(i, j int) bool {
		cmp, _ := lib.CompareVersions(versions[i], versions[j])
		return cmp < 0
	})
}

// Resolve decides how a server version is checked against a config schema, in this order:
//
//  1. A version whose minor has a schema uses it.
//  2. Otherwise allowFallback, a cluster's choice, selects the highest lower schema of the
//     same major version, for example 8.2.1 uses 8.2.0. The fallback never crosses a
//     major version, so 8.3.0 does not use 8.2.0, and it never picks a higher schema.
//  3. Otherwise allowUnvalidated, the operator's choice, lets the version run without a
//     schema.
//  4. Otherwise nothing is relaxed.
//
// In cases 1 and 4, and for a version that cannot be parsed, the version is returned
// unchanged. The management lib then sees exactly what it saw before this resolver
// existed, and reports an unsupported or invalid version itself.
func (r *Resolver) Resolve(version string, allowFallback, allowUnvalidated bool) SchemaResolution {
	unchanged := SchemaResolution{SchemaVersion: version}

	base, err := asconfig.BaseVersion(version)
	if err != nil {
		return unchanged
	}

	if _, ok := r.versions[base]; ok {
		return unchanged
	}

	if allowFallback {
		// base is an a.b.c, so it always has a major.
		major, _ := majorOf(base)

		if lower := r.nearestLower(major, base); lower != "" {
			return SchemaResolution{SchemaVersion: lower, FellBack: true}
		}
	}

	if allowUnvalidated {
		return SchemaResolution{Skip: true}
	}

	return unchanged
}

// nearestLower returns the highest schema version below base in the major version, or ""
// when there is none.
func (r *Resolver) nearestLower(major, base string) string {
	line := r.byMajor[major]
	for i := len(line) - 1; i >= 0; i-- {
		if cmp, err := lib.CompareVersions(line[i], base); err == nil && cmp < 0 {
			return line[i]
		}
	}

	return ""
}

// majorOf returns the major version, "a.b", of an a.b.c version. The epoch is part of
// it, so 8.1 and 9.1 are different major versions.
func majorOf(version string) (string, bool) {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 3 {
		return "", false
	}

	return parts[0] + "." + parts[1], true
}

// FallbackWarning is the message for a version validated against a lower version's schema.
func FallbackWarning(version, schemaVersion string) string {
	return fmt.Sprintf(
		"aerospike server version %s has no config schema; validating it against the %s schema "+
			"because %s is true. Parameters added after %s are rejected and parameters removed "+
			"since then are not caught", version, schemaVersion, FallbackField, schemaVersion)
}

// active holds the resolver the whole process uses. Init sets it once at startup and
// Resolve reads it on every call. It is nil until Init runs. It is an atomic pointer so
// it can be read from many goroutines, and swapped by tests, without a lock.
var active atomic.Pointer[Resolver]

// SetResolver installs r and returns the resolver it replaced.
func SetResolver(r *Resolver) *Resolver {
	return active.Swap(r)
}

// Resolve decides how a server version is checked against a config schema, for a cluster
// with the given validation policy. It reads both switches: the policy's fallback field
// and the operator's unvalidated-versions setting. The webhook and the reconciler both
// call it, so they always agree. Without a resolver from Init it returns version
// unchanged and leaves the lookup to the management lib, as before.
func Resolve(version string, policy *asdbv1.ValidationPolicySpec) SchemaResolution {
	r := active.Load()
	if r == nil {
		return SchemaResolution{SchemaVersion: version}
	}

	return r.Resolve(version, asdbv1.IsConfigSchemaFallbackAllowed(policy), asdbv1.AreUnvalidatedVersionsAllowed())
}
