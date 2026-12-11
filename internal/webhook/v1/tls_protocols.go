package v1

import (
	"fmt"
	"strings"
	"unicode"

	lib "github.com/aerospike/aerospike-management-lib"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

const (
	// twoStepExample is a protocols value that accepts both TLS 1.2 and TLS 1.3.
	twoStepExample = "TLSv1.2,+TLSv1.3"

	// tls13MinVersion is the first server version that accepts TLSv1.3 in protocols. Older servers refuse to
	// start if protocols names it.
	tls13MinVersion = "8.2.1"
)

// tlsVersionBits maps each protocols entry the operator checks to the TLS versions it stands for, one bit per
// version, keyed in lower case as the server matches names case-insensitively. Values with any other entry
// aren't checked.
//
// The operator's idea of "all" and of the default must never accept more than the server does.
var tlsVersionBits = map[string]uint8{
	"tlsv1": 1, "tlsv1.1": 2, "tlsv1.2": 4, "tlsv1.3": 8,
	// TODO: SERVER-2824 will add TLS 1.3 to "all". Don't add it here unconditionally: the operator also
	// manages clusters on older servers, where "all" has no TLS 1.3. Either keep this value (worst case, a
	// change that would have worked is blocked) or pick it by the cluster's server version.
	"all": 1 | 2 | 4,
}

// modernTLSVersions are TLS 1.2 and 1.3. FIPS mode ignores TLS 1.0 and 1.1, so two values that both accept a
// modern version only connect through a modern one.
const modernTLSVersions = 4 | 8

// tlsVersions returns the TLS versions a protocols value accepts, read the way the server reads it: entries
// are applied in order to an empty list, the first one sets it and later ones add (+) or remove (-) a
// version. ok is false when the value has an entry not in tlsVersionBits.
func tlsVersions(value string) (versions uint8, ok bool) {
	if value == "" {
		// TODO: SERVER-2824 will make the default "TLSv1.2,+TLSv1.3". Don't change this unconditionally,
		// for the same reason as "all" in tlsVersionBits: older servers keep TLS 1.2 only.
		return tlsVersionBits["tlsv1.2"], true
	}

	for _, entry := range strings.Split(strings.ToLower(value), ",") {
		bit, found := tlsVersionBits[strings.TrimLeft(entry, "+-")]
		if !found {
			return 0, false
		}

		switch entry[0] {
		case '+':
			versions |= bit
		case '-':
			versions &^= bit
		default:
			versions = bit
		}
	}

	return versions, true
}

// tlsProtocols returns the protocols value of each network.tls block of an Aerospike config, by block name.
func tlsProtocols(conf map[string]interface{}) map[string]string {
	network, _ := conf[asdbv1.ConfKeyNetwork].(map[string]interface{})
	blocks, _ := network[asdbv1.ConfKeyNetworkTLS].([]interface{})

	result := make(map[string]string, len(blocks))

	for _, block := range blocks {
		blockMap, ok := block.(map[string]interface{})
		if !ok {
			continue
		}

		name, _ := blockMap["name"].(string)
		protocols, _ := blockMap["protocols"].(string)

		result[name] = protocols
	}

	return result
}

// validateTLSProtocols rejects protocols values the server would misread or refuse:
//   - a space: the .conf parser stops at it, so "TLSv1.2 +TLSv1.3" silently means TLS 1.2 only;
//   - an entry without a + or - prefix after the first: the server refuses to start;
//   - TLSv1.3 on a server older than tls13MinVersion: the server refuses to start.
func validateTLSProtocols(version string, conf map[string]interface{}) error {
	for name, protocols := range tlsProtocols(conf) {
		if strings.ContainsFunc(protocols, unicode.IsSpace) {
			return fmt.Errorf("tls %q: protocols %q contains a space, and the server reads only up to it; "+
				"separate entries with commas, e.g. %q", name, protocols, twoStepExample)
		}

		for _, entry := range strings.Split(protocols, ",")[1:] {
			if strings.IndexAny(entry, "+-") != 0 {
				return fmt.Errorf("tls %q: protocols %q: entry %q needs a + or - prefix, as only the first "+
					"entry sets the list, e.g. %q", name, protocols, entry, twoStepExample)
			}
		}

		if cmp, err := lib.CompareVersions(version, tls13MinVersion); err == nil && cmp < 0 &&
			strings.Contains(strings.ToLower(protocols), "tlsv1.3") {
			return fmt.Errorf("tls %q: protocols %q: TLSv1.3 requires Aerospike Server >= %s, and image "+
				"version %s refuses to start with it", name, protocols, tls13MinVersion, version)
		}
	}

	return nil
}

// shareTLSVersion reports whether nodes on protocols values a and b can connect. When both accept TLS 1.2 or
// 1.3, a shared TLS 1.0 or 1.1 doesn't count, as FIPS mode ignores them. A value with an unknown entry is
// assumed to connect.
func shareTLSVersion(a, b string) bool {
	aVersions, aOK := tlsVersions(a)
	bVersions, bOK := tlsVersions(b)

	if !aOK || !bOK {
		return true
	}

	shared := aVersions & bVersions
	if aVersions&modernTLSVersions != 0 && bVersions&modernTLSVersions != 0 {
		shared &= modernTLSVersions
	}

	return shared != 0
}

// validateTLSProtocolsUpdate rejects a protocols change that shares no TLS version with a value nodes may still
// run: the old spec value, or the last applied one while a rolling restart is in progress. Nodes on the two
// values couldn't connect. Going back to the last applied value is allowed, so a split cluster can be
// recovered, and a cluster that never completed a reconcile isn't checked.
func validateTLSProtocolsUpdate(incomingSpec, outgoingSpec, currentStatus *asdbv1.AerospikeConfigSpec) error {
	if currentStatus == nil {
		return nil
	}

	appliedValues := tlsProtocols(currentStatus.Value)
	oldValues := tlsProtocols(outgoingSpec.Value)

	for name, newValue := range tlsProtocols(incomingSpec.Value) {
		oldValue, exists := oldValues[name]
		if !exists || newValue == oldValue {
			continue
		}

		running := []string{oldValue}

		if appliedValue, applied := appliedValues[name]; applied {
			if newValue == appliedValue {
				continue
			}

			running = append(running, appliedValue)
		}

		for _, value := range running {
			if !shareTLSVersion(value, newValue) {
				return fmt.Errorf("tls %q: protocols %q and %q share no TLS version, so nodes on %q couldn't "+
					"connect to restarted nodes during the rolling restart. Change it in two steps, through a "+
					"value that accepts both, e.g. %q, and let each rolling restart finish", name, value, newValue,
					value, twoStepExample)
			}
		}
	}

	return nil
}
