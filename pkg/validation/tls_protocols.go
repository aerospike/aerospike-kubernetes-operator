package validation

import (
	"fmt"
	"strings"

	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// TLSProtocolsTwoStepExample is a protocols value that accepts both TLS 1.2 and TLS 1.3.
const TLSProtocolsTwoStepExample = "TLSv1.2,+TLSv1.3"

// tlsVersionBits maps each protocol name the operator knows to the TLS versions it stands for, one bit per
// version, keyed in lower case as the server matches names case-insensitively. Other names are left to the
// server, so the operator doesn't need a change when the server adds one.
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

// fipsTLSVersions are the TLS versions FIPS mode allows: TLS 1.2 and 1.3. FIPS mode drops TLSv1 and TLSv1.1
// from protocols, so two values that both accept a FIPS version only connect through one.
const fipsTLSVersions = 4 | 8

// legacyTLSVersions are TLS 1.0 and 1.1, which FIPS mode ignores.
// 1 | 2 sets both bits, so the value is 3 (binary 0011).
const legacyTLSVersions = 1 | 2

// The bit for each TLS version, the same values as in tlsVersionBits.
const (
	tlsv1Bit  = 1 // binary 0001
	tlsv11Bit = 2 // binary 0010
	tlsv12Bit = 4 // binary 0100
	tls13Bit  = 8 // binary 1000
)

// getTLSVersionsFromProtocols returns the TLS versions a protocols value accepts, read the way the server
// reads it: entries are applied in order to an empty list, an entry with a + or - prefix adds or removes its
// versions, and one without sets the list, which is allowed only while the list is empty. Empty entries are
// skipped. known is false when the value has a name not in tlsVersionBits. It returns an error for an entry
// missing its prefix, which the server refuses to start with.
func getTLSVersionsFromProtocols(value string) (versions uint8, known bool, err error) {
	if value == "" {
		// TODO: SERVER-2824 will make the default "TLSv1.2,+TLSv1.3". Don't change this unconditionally,
		// for the same reason as "all" in tlsVersionBits: older servers keep TLS 1.2 only.
		return tlsVersionBits["tlsv1.2"], true, nil
	}

	known = true

	for _, entry := range strings.Split(value, ",") {
		if entry == "" {
			continue
		}

		action, protocol := entry[0], entry
		if action == '+' || action == '-' {
			protocol = entry[1:]
		}

		bits, found := tlsVersionBits[strings.ToLower(protocol)]
		known = known && found

		switch action {
		case '+':
			versions |= bits
		case '-':
			versions &^= bits
		default:
			if versions != 0 {
				return 0, false, fmt.Errorf("entry %q needs a + or - prefix, as an entry without one sets "+
					"the list, e.g. %q", entry, TLSProtocolsTwoStepExample)
			}

			versions = bits
		}
	}

	return versions, known, nil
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

// validateTLSProtocols rejects protocols values every server version refuses to start with: an entry without a
// + or - prefix once the list has versions in it. Protocol names are left to the server.
func validateTLSProtocols(conf map[string]interface{}) error {
	for name, protocols := range GetTLSProtocols(conf) {
		if _, _, err := getTLSVersionsFromProtocols(protocols); err != nil {
			return fmt.Errorf("tls %q: protocols %q: %w", name, protocols, err)
		}
	}

	return nil
}

// ValidateTLSProtocolsMode rejects a protocols value that would stop the server from starting,
// and warns when FIPS mode will ignore part of it. Set fips when service.enforce-fips is true.
//
// With fips set, the server ignores TLSv1 and TLSv1.1:
//   - "TLSv1.1" is an error, as no version is left.
//   - "TLSv1.1,+TLSv1.2" gives a warning, as the server uses TLSv1.2 only.
//
// Without fips, TLSv1.3 together with an older version needs every version in between:
//   - "TLSv1.1,+TLSv1.3" is an error, as TLSv1.2 is missing.
//   - "TLSv1.1,+TLSv1.2,+TLSv1.3" is fine.
//
// It skips a value with a name it doesn't know, such as "TLSv1.4", and leaves that to the server.
// It also skips a value with a missing + or - prefix, which validateTLSProtocols rejects.
func ValidateTLSProtocolsMode(fips bool, conf map[string]interface{}) (warnings []string, err error) {
	for name, protocols := range GetTLSProtocols(conf) {
		versions, known, parseErr := getTLSVersionsFromProtocols(protocols)
		if !known || parseErr != nil {
			continue
		}

		if !fips {
			if missing := tls13Gap(versions); missing != "" {
				return warnings, fmt.Errorf("tls %q: protocols %q allows TLSv1.3 and an older version but not %s "+
					"between them - add %s or remove the older version", name, protocols, missing, missing)
			}

			continue
		}

		// versions&fipsTLSVersions keeps only the TLS 1.2 and 1.3 bits.
		// 0 means neither is set, so nothing is left once FIPS drops TLS 1.0 and 1.1.
		if versions&fipsTLSVersions == 0 {
			return warnings, fmt.Errorf("tls %q: protocols %q leave none that FIPS mode allows - use TLSv1.2 "+
				"or TLSv1.3", name, protocols)
		}

		// versions&legacyTLSVersions keeps only the TLS 1.0 and 1.1 bits.
		// Not 0 means at least one is set, and FIPS will ignore it.
		if versions&legacyTLSVersions != 0 {
			warnings = append(warnings, fmt.Sprintf("tls %q: TLSv1 and TLSv1.1 are ignored in FIPS mode, "+
				"so protocols %q runs on TLSv1.2 and TLSv1.3 only", name, protocols))
		}
	}

	return warnings, nil
}

// tls13Gap returns the version missing between TLSv1.3 and an older version in versions, or "" if there is
// no gap. The server refuses such a value outside FIPS mode, as TLS 1.3 would never be negotiated.
func tls13Gap(versions uint8) string {
	// has reports whether the version's bit is set in versions.
	has := func(bit uint8) bool { return versions&bit != 0 }

	switch {
	case !has(tls13Bit):
		// No TLSv1.3, so there is nothing to have a gap below.
		return ""
	case has(tlsv1Bit) && !has(tlsv11Bit):
		// TLSv1 is set but TLSv1.1 is not.
		return "TLSv1.1"
	case (has(tlsv1Bit) || has(tlsv11Bit)) && !has(tlsv12Bit):
		// TLSv1 or TLSv1.1 is set but TLSv1.2 is not.
		return "TLSv1.2"
	default:
		return ""
	}
}

// ShareTLSVersion reports whether nodes on protocols values a and b can connect. When both accept TLS 1.2 or
// 1.3, a shared TLS 1.0 or 1.1 doesn't count, as FIPS mode ignores them. A value with a name not in
// tlsVersionBits, or one config validation rejects, is assumed to connect.
func ShareTLSVersion(a, b string) bool {
	aVersions, aKnown, _ := getTLSVersionsFromProtocols(a)
	bVersions, bKnown, _ := getTLSVersionsFromProtocols(b)

	if !aKnown || !bKnown {
		return true
	}

	shared := aVersions & bVersions
	if aVersions&fipsTLSVersions != 0 && bVersions&fipsTLSVersions != 0 {
		shared &= fipsTLSVersions
	}

	return shared != 0
}
