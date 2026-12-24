package v1

// Aerospike access control functions provides validation and reconciliation of access control.

import (
	"fmt"
	"net"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
)

// PrivilegeScope enumerates valid scopes for privileges.
type PrivilegeScope int

const (
	// Global scoped privileges.
	Global PrivilegeScope = iota

	// NamespaceSet is namespace and optional set scoped privilege.
	NamespaceSet
)

const (
	// AdminUsername for aerospike cluster
	AdminUsername = "admin"

	// DefaultAdminPassword si default admin user password.
	DefaultAdminPassword = "admin"
)

// roleNameForbiddenChars are characters forbidden in role name.
var roleNameForbiddenChars = []string{";", ":"}

// userNameForbiddenChars are characters forbidden in username.
var userNameForbiddenChars = []string{";", ":"}

// PredefinedRoles are all roles predefined in Aerospike server.
var PredefinedRoles = map[string]struct{}{
	"user-admin":     {}, //nolint:goconst // predefined role name reused across role/privilege maps
	"sys-admin":      {}, //nolint:goconst // predefined role name reused across role/privilege maps
	"data-admin":     {},
	"read":           {},
	"read-write":     {},
	"read-write-udf": {},
	"write":          {},
	"truncate":       {},
	"sindex-admin":   {},
	"udf-admin":      {},
	"masking-admin":  {},
	"read-masked":    {},
	"write-masked":   {},
}

// backupRestoreRoles are predefined roles that the server has only when started with --preview backup-restore.
var backupRestoreRoles = map[string]struct{}{
	"backup-admin":  {},
	"restore-admin": {},
}

// backupRestorePrivileges are global-only privileges that the server has only when started with
// --preview backup-restore.
var backupRestorePrivileges = map[string]struct{}{
	"backup-admin":  {},
	"restore-admin": {},
}

// IsPredefinedRole indicates if the server treats roleName as a predefined role,
// given the preview features it is started with.
func IsPredefinedRole(roleName string, previewFeatures []string) bool {
	if _, ok := PredefinedRoles[roleName]; ok {
		return true
	}

	_, ok := backupRestoreRoles[roleName]

	return ok && IsPreviewFeatureEnabled(previewFeatures, PreviewFeatureBackupRestore)
}

// Expect at least one user with these required roles.
var requiredRoles = []string{
	"sys-admin",
	"user-admin",
}

// Privileges are all privilege string allowed in the spec and associated scopes.
var Privileges = map[string][]PrivilegeScope{
	"read":           {Global, NamespaceSet},
	"write":          {Global, NamespaceSet},
	"read-write":     {Global, NamespaceSet},
	"read-write-udf": {Global, NamespaceSet},
	"data-admin":     {Global},
	"sys-admin":      {Global},
	"user-admin":     {Global},
	"truncate":       {Global, NamespaceSet},
	"sindex-admin":   {Global},
	"udf-admin":      {Global},
	"masking-admin":  {Global, NamespaceSet},
	"read-masked":    {Global, NamespaceSet},
	"write-masked":   {Global, NamespaceSet},
}

// IsAerospikeAccessControlValid validates the accessControl specification in the clusterSpec.
//
// Asserts that the AerospikeAccessControlSpec
//
//	has correct references to other objects like namespaces
//	follows rules defined https://www.aerospike.com/docs/guide/limitations.html
//	follows rules found through server code inspection for e.g. predefined roles
//	meets operator requirements. For e.g. the necessity to have at least one sys-admin and user-admin user.
func IsAerospikeAccessControlValid(aerospikeClusterSpec *AerospikeClusterSpec) (
	bool, error,
) {
	enabled, err := IsSecurityEnabled(aerospikeClusterSpec.AerospikeConfig.Value)
	if err != nil {
		return false, err
	}

	if !enabled {
		return true, nil
	}

	if aerospikeClusterSpec.AerospikeAccessControl == nil {
		return false, fmt.Errorf("security is enabled but access control is missing")
	}

	// Collect all logical namespace names from every rack's effective config.
	nsNames := GetAllNamespaceNames(aerospikeClusterSpec)

	// Validate roles (quota check uses global config; privilege check uses nsNames).
	_, err = isRoleSpecValid(
		aerospikeClusterSpec.AerospikeAccessControl.Roles,
		*aerospikeClusterSpec.AerospikeConfig,
		nsNames,
		aerospikeClusterSpec.PreviewFeatures,
	)
	if err != nil {
		return false, err
	}

	roleMap := GetRolesFromSpec(aerospikeClusterSpec)

	// Validate users.
	_, err = isUserSpecValid(
		aerospikeClusterSpec.Image, aerospikeClusterSpec.AerospikeAccessControl.Users, roleMap,
		aerospikeClusterSpec.PreviewFeatures, IsFIPSEnforced(aerospikeClusterSpec),
	)
	if err != nil {
		return false, err
	}

	return true, nil
}

// GetRolesFromSpec returns roles or an empty map from the spec.
func GetRolesFromSpec(spec *AerospikeClusterSpec) map[string]AerospikeRoleSpec {
	var roles = map[string]AerospikeRoleSpec{}

	if spec.AerospikeAccessControl != nil {
		for _, roleSpec := range spec.AerospikeAccessControl.Roles {
			roles[roleSpec.Name] = roleSpec
		}
	}

	return roles
}

// GetUsersFromSpec returns users or an empty map from the spec.
func GetUsersFromSpec(spec *AerospikeClusterSpec) map[string]AerospikeUserSpec {
	var users = map[string]AerospikeUserSpec{}

	if spec.AerospikeAccessControl != nil {
		for _, userSpec := range spec.AerospikeAccessControl.Users {
			users[userSpec.Name] = userSpec
		}
	}

	return users
}

// GetAdminUserFromSpec returns admin user from the spec.
func GetAdminUserFromSpec(spec *AerospikeClusterSpec) *AerospikeUserSpec {
	if spec.AerospikeAccessControl != nil {
		for _, userSpec := range spec.AerospikeAccessControl.Users {
			if userSpec.Name == AdminUsername {
				return &userSpec
			}
		}
	}

	return nil
}

func validateRoleQuotaParam(
	roleSpec AerospikeRoleSpec, aerospikeConfigSpec *AerospikeConfigSpec,
) error {
	if roleSpec.ReadQuota > 0 || roleSpec.WriteQuota > 0 {
		enabled, err := IsAttributeEnabled(
			aerospikeConfigSpec.Value, "security", "enable-quotas",
		)
		if err != nil {
			return err
		}

		if !enabled {
			return fmt.Errorf(
				"security.enable-quotas is set to false but quota params are: "+
					"ReadQuota: %d  WriteQuota: %d", roleSpec.ReadQuota,
				roleSpec.WriteQuota,
			)
		}
	}

	return nil
}

// isRoleSpecValid indicates if input role spec is valid.
// nsNames is the set of all logical namespace names
// present across all racks, used to validate namespace-scoped privileges.
func isRoleSpecValid(
	roles []AerospikeRoleSpec, aerospikeConfigSpec AerospikeConfigSpec, nsNames sets.Set[string],
	previewFeatures []string,
) (bool, error) {
	seenRoles := map[string]bool{}
	for _, roleSpec := range roles {
		_, isSeen := seenRoles[roleSpec.Name]
		if isSeen {
			// Cannot have duplicate role entries.
			return false, fmt.Errorf(
				"duplicate entry for role: %s", roleSpec.Name,
			)
		}

		seenRoles[roleSpec.Name] = true

		if IsPredefinedRole(roleSpec.Name, previewFeatures) {
			// Cannot modify or add predefined roles.
			return false, fmt.Errorf("cannot create or modify predefined role: %s", roleSpec.Name)
		}

		if _, err := isRoleNameValid(roleSpec.Name); err != nil {
			return false, err
		}

		if err := validateRoleQuotaParam(roleSpec, &aerospikeConfigSpec); err != nil {
			return false, err
		}

		// Validate privileges.
		seenPrivileges := map[string]bool{}
		for _, privilege := range roleSpec.Privileges {
			_, isSeen := seenPrivileges[privilege]

			if isSeen {
				// Cannot have duplicate privilege entries.
				return false, fmt.Errorf(
					"duplicate privilege: %s for role: %s", privilege,
					roleSpec.Name,
				)
			}

			seenPrivileges[privilege] = true

			if _, err := isPrivilegeValid(privilege, nsNames, previewFeatures); err != nil {
				return false, fmt.Errorf(
					"role '%s' has invalid privilege: %v", roleSpec.Name, err,
				)
			}
		}

		// Validate whitelist.
		seenNetAddresses := map[string]bool{}
		for _, netAddress := range roleSpec.Whitelist {
			_, isSeen := seenNetAddresses[netAddress]

			if isSeen {
				// Cannot have duplicate whitelist entries.
				return false, fmt.Errorf(
					"duplicate whitelist: %s for role: %s", netAddress,
					roleSpec.Name,
				)
			}

			seenNetAddresses[netAddress] = true

			if _, err := isNetAddressValid(netAddress); err != nil {
				return false, fmt.Errorf(
					"role '%s' has invalid whitelist: %v", roleSpec.Name, err,
				)
			}
		}
	}

	return true, nil
}

// Indicates if a role name is valid.
func isRoleNameValid(roleName string) (bool, error) {
	if strings.TrimSpace(roleName) == "" {
		return false, fmt.Errorf("role name cannot be empty")
	}

	for _, forbiddenChar := range roleNameForbiddenChars {
		if strings.Contains(roleName, forbiddenChar) {
			return false, fmt.Errorf(
				"role name '%s' cannot contain  %s", roleName, forbiddenChar,
			)
		}
	}

	return true, nil
}

// Indicates if privilege is a valid privilege.
// nsNames is the set of all logical namespace names present across all racks.
func isPrivilegeValid(privilege string, nsNames sets.Set[string], previewFeatures []string) (bool, error) {
	parts := strings.Split(privilege, ".")

	scopes, ok := Privileges[parts[0]]
	if !ok {
		if _, isBackupRestore := backupRestorePrivileges[parts[0]]; !isBackupRestore {
			return false, fmt.Errorf("invalid privilege %s", privilege)
		}

		if !IsPreviewFeatureEnabled(previewFeatures, PreviewFeatureBackupRestore) {
			return false, fmt.Errorf("privilege %s needs %q in spec.previewFeatures", privilege,
				PreviewFeatureBackupRestore)
		}

		// Privilege codes below 10 carry no namespace or set on the wire, so a scope would be silently dropped.
		// See canScope: https://github.com/aerospike/aerospike-client-go/blob/v8.11.0/privilege.go#L194-L196
		scopes = []PrivilegeScope{Global}
	}

	nParts := len(parts)

	if nParts > 3 {
		return false, fmt.Errorf("invalid privilege %s", privilege)
	}

	if nParts > 1 {
		// This privilege should necessarily have NamespaceSet scope.
		if !scopeContains(scopes, NamespaceSet) {
			return false, fmt.Errorf(
				"privilege %s cannot have namespace or set scope", privilege,
			)
		}

		namespaceName := parts[1]

		if !nsNames.Has(namespaceName) {
			return false, fmt.Errorf(
				"for privilege %s, namespace %s not configured", privilege,
				namespaceName,
			)
		}

		if nParts == 3 {
			// TODO Validate set name
			setName := parts[2]

			if strings.TrimSpace(setName) == "" {
				return false, fmt.Errorf(
					"for privilege %s invalid set name", privilege,
				)
			}
		}
	}

	return true, nil
}

// isNetAddressValid Indicates if network/address specification is valid.
func isNetAddressValid(address string) (bool, error) {
	ip := net.ParseIP(address)

	if ip != nil {
		// This is a valid IP address.
		return true, nil
	}

	// Try parsing as CIDR
	_, ipNet, err := net.ParseCIDR(address)
	if err != nil {
		return false, fmt.Errorf("invalid address %s", address)
	}

	if ipNet.String() != address {
		return false, fmt.Errorf(
			"invalid CIDR %s - suggested CIDR %v", address, ipNet,
		)
	}

	return true, nil
}

// scopeContains indicates if scopes contains the queryScope.
func scopeContains(scopes []PrivilegeScope, queryScope PrivilegeScope) bool {
	for _, scope := range scopes {
		if scope == queryScope {
			return true
		}
	}

	return false
}

// subset returns true if the first array is completely
// contained in the second array. There must be at least
// the same number of duplicate values in second as there
// are in first.
func subset(first, second []string) bool {
	set := make(map[string]int)

	for _, value := range second {
		set[value]++
	}

	for _, value := range first {
		count, found := set[value]

		switch {
		case !found:
			return false
		case count < 1:
			return false
		default:
			set[value] = count - 1
		}
	}

	return true
}

// isUserSpecValid indicates if input user specification is valid.
func isUserSpecValid(
	image string, users []AerospikeUserSpec, roles map[string]AerospikeRoleSpec, previewFeatures []string,
	fipsEnforced bool,
) (bool, error) {
	requiredRolesUserFound := false
	seenUsers := map[string]bool{}
	isFederal := IsFederal(image)

	for _, userSpec := range users {
		_, isSeen := seenUsers[userSpec.Name]

		if isSeen {
			// Cannot have duplicate user entries.
			return false, fmt.Errorf(
				"duplicate entry for user: %s", userSpec.Name,
			)
		}

		seenUsers[userSpec.Name] = true

		if _, err := isUserNameValid(userSpec.Name); err != nil {
			return false, err
		}

		// Validate roles.
		seenRoles := map[string]bool{}

		for _, roleName := range userSpec.Roles {
			_, isSeen := seenRoles[roleName]

			if isSeen {
				// Cannot have duplicate roles.
				return false, fmt.Errorf(
					"duplicate role: %s for user: %s", roleName, userSpec.Name,
				)
			}

			seenRoles[roleName] = true

			if _, ok := roles[roleName]; !ok {
				// Check is this is a predefined role.
				if !IsPredefinedRole(roleName, previewFeatures) {
					// Neither a specified role nor a predefined role.
					return false, fmt.Errorf(
						"user '%s' has non-existent role %s", userSpec.Name,
						roleName,
					)
				}
			}
		}

		hasSecret := strings.TrimSpace(userSpec.SecretName) != ""

		//nolint:exhaustive // As new auth modes are added, we may need to update this code.
		switch userSpec.AuthMode {
		case AerospikeAuthModePKIOnly:
			if hasSecret {
				return false, fmt.Errorf("user %s cannot set secretName when authMode is PKIOnly", userSpec.Name)
			}
		default:
			if isFederal {
				return false, fmt.Errorf("authMode for all users must be PKI with Federal Edition")
			}

			// FIPS mode rejects password logins.
			if fipsEnforced {
				return false, fmt.Errorf("authMode for all users must be PKIOnly when service.enforce-fips is true")
			}

			// TODO: We should validate actual password here but we cannot read the secret here.
			// Will have to be done at the time of creating the user!
			// Internal or empty authMode requires a secret for password
			if !hasSecret {
				return false, fmt.Errorf("user %s has empty secret name", userSpec.Name)
			}
		}

		if subset(
			requiredRoles, userSpec.Roles,
		) && userSpec.Name == AdminUsername {
			// We found admin user that has the required roles.
			requiredRolesUserFound = true
		}
	}

	if !requiredRolesUserFound {
		return false, fmt.Errorf(
			"no admin user with required roles: %v found", requiredRoles,
		)
	}

	return true, nil
}

// isUserNameValid Indicates if a username is valid.
func isUserNameValid(userName string) (bool, error) {
	if strings.TrimSpace(userName) == "" {
		return false, fmt.Errorf("username cannot be empty")
	}

	for _, forbiddenChar := range userNameForbiddenChars {
		if strings.Contains(userName, forbiddenChar) {
			return false, fmt.Errorf(
				"username '%s' cannot contain  %s", userName, forbiddenChar,
			)
		}
	}

	return true, nil
}
