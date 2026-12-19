package validation

import (
	"fmt"
	"strings"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
	lib "github.com/aerospike/aerospike-management-lib"
)

const (
	// TLSProtocolsTwoStepExample is a protocols value that accepts both TLS 1.2 and TLS 1.3.
	TLSProtocolsTwoStepExample = "TLSv1.2,+TLSv1.3"

	// minVersionForTLS13 is the first server version that accepts TLSv1.3 in protocols. Older servers refuse to
	// start if protocols names it.
	minVersionForTLS13 = "8.2.1.0"
)

// tlsVersionBits maps each protocol name the server accepts in protocols to the TLS versions it stands for, one
// bit per version, keyed in lower case as the server matches names case-insensitively. The server refuses to
// start with any other name.
//
// The operator's idea of "all" and of the default must never accept more than the server does.
var tlsVersionBits = map[string]uint8{
	"tlsv1": 1, "tlsv1.1": 2, "tlsv1.2": 4, "tlsv1.3": 8,
	// TODO: SERVER-2824 will add TLS 1.3 to "all". Don't add it here unconditionally: the operator also
	// manages clusters on older servers, where "all" has no TLS 1.3. Either keep this value (worst case, a
	// change that would have worked is blocked) or pick it by the cluster's server version.
	"all": 1 | 2 | 4,
	// The server accepts SSLv3 but ignores it.
	"sslv3": 0,
}

// tlsProtocolNames lists the names in tlsVersionBits as the server spells them, for error messages.
const tlsProtocolNames = "TLSv1, TLSv1.1, TLSv1.2, TLSv1.3, all and SSLv3"

// fipsTLSVersions are the TLS versions FIPS mode allows: TLS 1.2 and 1.3. FIPS mode drops TLSv1 and TLSv1.1
// from protocols, so two values that both accept a FIPS version only connect through one.
const fipsTLSVersions = 4 | 8

// getTLSVersionsFromProtocols returns the TLS versions a protocols value accepts, read the way the server
// reads it: entries are applied in order to an empty list, an entry with a + or - prefix adds or removes its
// versions, and one without sets the list, which is allowed only while the list is empty. Empty entries are
// skipped. It returns an error for a value the server refuses to start with.
func getTLSVersionsFromProtocols(value string) (uint8, error) {
	if value == "" {
		// TODO: SERVER-2824 will make the default "TLSv1.2,+TLSv1.3". Don't change this unconditionally,
		// for the same reason as "all" in tlsVersionBits: older servers keep TLS 1.2 only.
		return tlsVersionBits["tlsv1.2"], nil
	}

	var versions uint8

	for _, entry := range strings.Split(value, ",") {
		if entry == "" {
			continue
		}

		action, protocol := entry[0], entry
		if action == '+' || action == '-' {
			protocol = entry[1:]
		}

		bits, known := tlsVersionBits[strings.ToLower(protocol)]
		if !known {
			return 0, fmt.Errorf("unknown protocol %q; the server accepts %s", protocol, tlsProtocolNames)
		}

		switch action {
		case '+':
			versions |= bits
		case '-':
			versions &^= bits
		default:
			if versions != 0 {
				return 0, fmt.Errorf("entry %q needs a + or - prefix, as an entry without one sets the "+
					"list, e.g. %q", entry, TLSProtocolsTwoStepExample)
			}

			versions = bits
		}
	}

	return versions, nil
}

// GetTLSProtocols returns the protocols value of each network.tls block of an Aerospike config, by block name,
// as the server reads it: its config file parser keeps a value up to the first whitespace.
func GetTLSProtocols(conf map[string]interface{}) map[string]string {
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

		if fields := strings.Fields(protocols); len(fields) > 0 {
			protocols = fields[0]
		}

		result[name] = protocols
	}

	return result
}

// ValidateTLSProtocols rejects protocols values the server refuses to start with:
//   - a protocol name it doesn't know;
//   - an entry without a + or - prefix once the list has versions in it;
//   - TLSv1.3 on a server older than minVersionForTLS13.
func ValidateTLSProtocols(version string, conf map[string]interface{}) error {
	for name, protocols := range GetTLSProtocols(conf) {
		if _, err := getTLSVersionsFromProtocols(protocols); err != nil {
			return fmt.Errorf("tls %q: protocols %q: %w", name, protocols, err)
		}

		if cmp, err := lib.CompareVersions(version, minVersionForTLS13); err == nil && cmp < 0 &&
			strings.Contains(strings.ToLower(protocols), "tlsv1.3") {
			return fmt.Errorf("tls %q: protocols %q: TLSv1.3 requires Aerospike Server >= %s, and image "+
				"version %s refuses to start with it", name, protocols, minVersionForTLS13, version)
		}
	}

	return nil
}

// ShareTLSVersion reports whether nodes on protocols values a and b can connect. When both accept TLS 1.2 or
// 1.3, a shared TLS 1.0 or 1.1 doesn't count, as FIPS mode ignores them. A value the server refuses is
// assumed to connect: ValidateTLSProtocols reports it.
func ShareTLSVersion(a, b string) bool {
	aVersions, aErr := getTLSVersionsFromProtocols(a)
	bVersions, bErr := getTLSVersionsFromProtocols(b)

	if aErr != nil || bErr != nil {
		return true
	}

	shared := aVersions & bVersions
	if aVersions&fipsTLSVersions != 0 && bVersions&fipsTLSVersions != 0 {
		shared &= fipsTLSVersions
	}

	return shared != 0
}
