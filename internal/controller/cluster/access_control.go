package cluster

// Aerospike access control reconciliation of access control.

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"

	as "github.com/aerospike/aerospike-client-go/v8"
	astypes "github.com/aerospike/aerospike-client-go/v8/types"
	asdbv1 "github.com/aerospike/aerospike-kubernetes-operator/v4/api/v1"
)

// logger type alias.
type logger = logr.Logger

const (

	// Error marker for user not found errors.
	userNotFoundErr = "Invalid user"

	// Error marker for role not found errors.
	roleNotFoundErr = "Invalid role"

	// noPassword is a special password. The server disables password login for a user that has it.
	noPassword = "nopassword"
)

// AerospikeAdminCredentials to use for aerospike clients.
//
// Returns a tuple of admin username and password to use. If the cluster is not security
// enabled both username and password will be zero strings.
func AerospikeAdminCredentials(
	ctx context.Context,
	desiredState, currentState *asdbv1.AerospikeClusterSpec,
	passwordProvider AerospikeUserPasswordProvider,
) (user, pass string, err error) {
	if desiredState.AerospikeAccessControl == nil {
		// Security not enabled.
		return "", "", nil
	}

	// If federal image or enforce-fips is set, return empty user and empty password.
	// Both only allow PKI logins, so the operator logs in with its client certificate.
	if asdbv1.IsFederal(desiredState.Image) || asdbv1.IsFIPSEnforced(desiredState) {
		return "", "", nil
	}

	if currentState.AerospikeAccessControl == nil {
		// We haven't yet set up access control. Use default password.
		return asdbv1.AdminUsername, passwordProvider.GetDefaultPassword(ctx, desiredState), nil
	}

	adminUserSpec, ok := asdbv1.GetUsersFromSpec(currentState)[asdbv1.AdminUsername]
	if !ok {
		// Should not happen on a validated spec.
		return "", "", fmt.Errorf(
			"%s user missing in access control", asdbv1.AdminUsername,
		)
	}

	// If authMode PKIOnly is set for admin user in status, return empty user and empty password.
	if adminUserSpec.AuthMode == asdbv1.AerospikeAuthModePKIOnly {
		return "", "", nil
	}

	password, err := passwordProvider.Get(
		ctx, asdbv1.AdminUsername, &adminUserSpec,
	)
	if err != nil {
		return "", "", err
	}

	return asdbv1.AdminUsername, password, nil
}

// reconcileAccessControl reconciles access control to ensure current state moves to the desired state.
func (r *SingleClusterReconciler) reconcileAccessControl(
	ctx context.Context,
	client *as.Client,
	passwordProvider AerospikeUserPasswordProvider,
) error {
	desired := &r.aeroCluster.Spec

	currentState, err := asdbv1.CopyStatusToSpec(&r.aeroCluster.Status.AerospikeClusterStatusSpec)
	if err != nil {
		return fmt.Errorf("copy cluster status to spec: %w", err)
	}

	// Get admin policy based in desired state so that new timeout updates can be applied. It is safe.
	adminPolicy := GetAdminPolicy(desired)
	desiredRoles := asdbv1.GetRolesFromSpec(desired)
	currentRoles := asdbv1.GetRolesFromSpec(currentState)

	if err := r.reconcileRoles(
		desiredRoles, currentRoles, client, adminPolicy,
	); err != nil {
		return err
	}

	desiredUsers := asdbv1.GetUsersFromSpec(desired)
	currentUsers := asdbv1.GetUsersFromSpec(currentState)

	return r.reconcileUsers(
		ctx, desiredUsers, currentUsers, passwordProvider, client, adminPolicy,
	)
}

// GetAdminPolicy returns the AdminPolicy to use for performing access control operations.
func GetAdminPolicy(clusterSpec *asdbv1.AerospikeClusterSpec) as.AdminPolicy {
	if clusterSpec.AerospikeAccessControl == nil || clusterSpec.AerospikeAccessControl.AdminPolicy == nil {
		return *as.NewAdminPolicy()
	}

	specAdminPolicy := *clusterSpec.AerospikeAccessControl.AdminPolicy

	return as.AdminPolicy{Timeout: time.Duration(specAdminPolicy.Timeout) * time.Millisecond}
}

// reconcileRoles reconciles roles to take them from current to desired.
func (r *SingleClusterReconciler) reconcileRoles(
	desired map[string]asdbv1.AerospikeRoleSpec,
	current map[string]asdbv1.AerospikeRoleSpec, client *as.Client,
	adminPolicy as.AdminPolicy,
) error {
	// List roles in the cluster.
	currentRoleNames := make([]string, 0, len(current))
	for roleName := range current {
		currentRoleNames = append(currentRoleNames, roleName)
	}

	// List roles needed in the desired list.
	requiredRoleNames := make([]string, 0, len(desired))
	for roleName := range desired {
		requiredRoleNames = append(requiredRoleNames, roleName)
	}

	// Create a list of role commands to drop.
	rolesToDrop := SliceSubtract(currentRoleNames, requiredRoleNames)
	roleReconcileCmds := make([]aerospikeAccessControlReconcileCmd, 0, len(rolesToDrop)+len(desired))

	for _, roleToDrop := range rolesToDrop {
		if !asdbv1.IsPredefinedRole(roleToDrop, r.aeroCluster.Spec.PreviewFeatures) {
			// Not a predefined role and can be dropped.
			roleReconcileCmds = append(
				roleReconcileCmds, aerospikeRoleDrop{name: roleToDrop},
			)
		}
	}

	for roleName, roleSpec := range desired {
		roleReconcileCmds = append(
			roleReconcileCmds, aerospikeRoleCreateUpdate{
				name: roleName, privileges: roleSpec.Privileges,
				whitelist: roleSpec.Whitelist, readQuota: roleSpec.ReadQuota,
				writeQuota: roleSpec.WriteQuota,
			},
		)
	}

	// execute all commands.
	for _, cmd := range roleReconcileCmds {
		if err := cmd.execute(client, &adminPolicy, r.Log, r.Recorder, r.aeroCluster); err != nil {
			return err
		}
	}

	return nil
}

// reconcileUsers reconciles users to take them from current to desired.
func (r *SingleClusterReconciler) reconcileUsers(
	ctx context.Context,
	desired map[string]asdbv1.AerospikeUserSpec,
	current map[string]asdbv1.AerospikeUserSpec,
	passwordProvider AerospikeUserPasswordProvider, client *as.Client,
	adminPolicy as.AdminPolicy,
) error {
	// List users in the cluster.
	currentUserNames := make([]string, 0, len(current))
	for userName := range current {
		currentUserNames = append(currentUserNames, userName)
	}

	// List users needed in the desired list.
	requiredUserNames := make([]string, 0, len(desired))
	for userName := range desired {
		requiredUserNames = append(requiredUserNames, userName)
	}

	// Create a list of user commands to drop.
	usersToDrop := SliceSubtract(currentUserNames, requiredUserNames)
	userReconcileCmds := make([]aerospikeAccessControlReconcileCmd, 0, len(usersToDrop)+len(desired))

	for _, userToDrop := range usersToDrop {
		userReconcileCmds = append(
			userReconcileCmds, aerospikeUserDrop{name: userToDrop},
		)
	}

	// Admin user update command should be executed last to ensure admin password
	// update does not disrupt reconciliation.
	var adminUpdateCmd *aerospikeUserCreateUpdate

	isFederal := asdbv1.IsFederal(r.aeroCluster.Spec.Image)
	// The status image changes only when the upgrade completes, so this is true during a federal to enterprise upgrade.
	wasFederal := asdbv1.IsFederal(r.aeroCluster.Status.Image)

	for userName := range desired {
		userSpec := desired[userName]
		currUserSpec, found := current[userName]

		// password determines whether to set/update the user's password:
		//   - nil: don't change the password (user already configured correctly)
		//   - "": empty password (for PKIOnly users on federal images)
		//   - "nopassword": disable password auth (for PKIOnly users on Enterprise images)
		//   - <real password>: actual password from secret for Internal auth users

		var password *string

		isAdmin := userName == asdbv1.AdminUsername

		switch {
		case isFederal:
			// Federal images only support PKIOnly authentication mode.
			// For new non-admin users, set an empty password.
			// Admin users and existing users don't need password changes.
			if !found && !isAdmin {
				pwd := ""
				password = &pwd
			}

		case asdbv1.IsAuthModeInternal(userSpec.AuthMode):
			// Enterprise with Internal auth: real password from provider
			pwd, err := passwordProvider.Get(ctx, userName, &userSpec)
			if err != nil {
				return err
			}

			password = &pwd

		case needsPasswordDisabled(&userSpec, &currUserSpec, found, wasFederal):
			// Enterprise with PKIOnly or transitioning to PKIOnly: set "nopassword" to disable password auth
			pwd := noPassword
			password = &pwd
		}

		cmd := aerospikeUserCreateUpdate{
			name: userName, password: password, roles: userSpec.Roles,
		}

		if isAdmin {
			adminUpdateCmd = &cmd
		} else {
			userReconcileCmds = append(userReconcileCmds, cmd)
		}
	}

	if adminUpdateCmd != nil {
		// Append admin user update command the last.
		userReconcileCmds = append(userReconcileCmds, *adminUpdateCmd)
	}

	for _, cmd := range userReconcileCmds {
		if err := cmd.execute(client, &adminPolicy, r.Log, r.Recorder, r.aeroCluster); err != nil {
			return err
		}
	}

	return nil
}

// needsPasswordDisabled returns true if password login must be disabled for a user on an Enterprise image.
// This is needed for a PKIOnly user that can still have a password:
//   - a new user
//   - a user changing from Internal to PKIOnly
//   - any user while the cluster moves from federal to enterprise. It is PKIOnly in status,
//     but the server can still have a password for it.
func needsPasswordDisabled(userSpec, currUserSpec *asdbv1.AerospikeUserSpec, found, wasFederal bool) bool {
	return userSpec.AuthMode == asdbv1.AerospikeAuthModePKIOnly &&
		(!found || wasFederal || asdbv1.IsAuthModeInternal(currUserSpec.AuthMode))
}

// isPasswordAlreadyDisabled returns true if changing the password to "nopassword" failed because the user
// already has it. This happens when a reconcile is retried. The server allows no password change for such a user.
func isPasswordAlreadyDisabled(password string, err as.Error) bool {
	return password == noPassword && err != nil && err.Matches(astypes.FORBIDDEN_PASSWORD)
}

// privilegeStringToAerospikePrivilege converts privilegeString to an Aerospike privilege.
func privilegeStringToAerospikePrivilege(privilegeStrings []string) (
	[]as.Privilege, error,
) {
	aerospikePrivileges := make([]as.Privilege, 0, len(privilegeStrings))

	for _, privilege := range privilegeStrings {
		parts := strings.Split(privilege, ".")
		privilegeCode := parts[0]
		namespaceName := ""
		setName := ""
		nParts := len(parts)

		switch nParts {
		case 2:
			namespaceName = parts[1]

		case 3:
			namespaceName = parts[1]
			setName = parts[2]
		}

		var code = as.Read //nolint:ineffassign // type is a private type in the pkg

		switch privilegeCode {
		case "read":
			code = as.Read

		case "write":
			code = as.Write

		case "read-write":
			code = as.ReadWrite

		case "read-write-udf":
			code = as.ReadWriteUDF

		case "data-admin":
			code = as.DataAdmin

		case "sys-admin":
			code = as.SysAdmin

		case "user-admin":
			code = as.UserAdmin

		case "truncate":
			code = as.Truncate

		case "sindex-admin":
			code = as.SIndexAdmin

		case "udf-admin":
			code = as.UDFAdmin

		case "masking-admin":
			code = as.MaskingAdmin

		case "read-masked":
			code = as.ReadMasked

		case "write-masked":
			code = as.WriteMasked

		case "backup-admin":
			code = as.BackupAdmin

		case "restore-admin":
			code = as.RestoreAdmin

		default:
			return nil, fmt.Errorf("unknown privilege %s", privilegeCode)
		}

		aerospikePrivilege := as.Privilege{
			Code: code, Namespace: namespaceName, SetName: setName,
		}
		aerospikePrivileges = append(aerospikePrivileges, aerospikePrivilege)
	}

	return aerospikePrivileges, nil
}

// AerospikePrivilegeToPrivilegeString converts aerospikePrivilege to controller spec privilege string.
func AerospikePrivilegeToPrivilegeString(aerospikePrivileges []as.Privilege) (
	[]string, error,
) {
	privileges := make([]string, 0, len(aerospikePrivileges))

	for _, aerospikePrivilege := range aerospikePrivileges {
		var buffer bytes.Buffer

		switch aerospikePrivilege.Code {
		case as.Read:
			buffer.WriteString("read")

		case as.Write:
			buffer.WriteString("write")

		case as.ReadWrite:
			buffer.WriteString("read-write")

		case as.ReadWriteUDF:
			buffer.WriteString("read-write-udf")

		case as.DataAdmin:
			buffer.WriteString("data-admin")

		case as.SysAdmin:
			buffer.WriteString("sys-admin")

		case as.UserAdmin:
			buffer.WriteString("user-admin")

		case as.Truncate:
			buffer.WriteString("truncate")

		case as.SIndexAdmin:
			buffer.WriteString("sindex-admin")

		case as.UDFAdmin:
			buffer.WriteString("udf-admin")

		case as.MaskingAdmin:
			buffer.WriteString("masking-admin")

		case as.ReadMasked:
			buffer.WriteString("read-masked")

		case as.WriteMasked:
			buffer.WriteString("write-masked")

		case as.BackupAdmin:
			buffer.WriteString("backup-admin")

		case as.RestoreAdmin:
			buffer.WriteString("restore-admin")

		default:
			return nil, fmt.Errorf(
				"unknown privilege code %v", aerospikePrivilege.Code,
			)
		}

		if aerospikePrivilege.Namespace != "" {
			buffer.WriteString(".")
			buffer.WriteString(aerospikePrivilege.Namespace)

			if aerospikePrivilege.SetName != "" {
				buffer.WriteString(".")
				buffer.WriteString(aerospikePrivilege.SetName)
			}
		}

		privileges = append(privileges, buffer.String())
	}

	return privileges, nil
}

// AerospikeUserPasswordProvider provides password for a give user..
type AerospikeUserPasswordProvider interface {
	// Get returns the password for username.
	Get(ctx context.Context, username string, userSpec *asdbv1.AerospikeUserSpec) (
		string, error,
	)

	// GetDefaultPassword returns the default password for cluster using AerospikeClusterSpec.
	GetDefaultPassword(ctx context.Context, spec *asdbv1.AerospikeClusterSpec) string
}

// aerospikeAccessControlReconcileCmd commands needed to Reconcile a single access control entry,
// for example a role or a user.
type aerospikeAccessControlReconcileCmd interface {
	// Execute executes the command. The implementation should be idempotent.
	execute(
		client *as.Client, adminPolicy *as.AdminPolicy, logger logger, recorder record.EventRecorder,
		aeroCluster *asdbv1.AerospikeCluster,
	) error
}

// aerospikeRoleCreateUpdate creates or updates an Aerospike role.
type aerospikeRoleCreateUpdate struct {
	// The role's name.
	name string

	// The privileges to set for the role. These privileges and only these privileges will be granted to the role
	// after this operation.
	privileges []string

	// The whitelist to set for the role. These whitelist addresses and only these whitelist addresses will be
	// granted to the role after this operation.
	whitelist []string

	// The readQuota specifies the read query rate that is permitted for the current role.
	readQuota uint32

	// The writeQuota specifies the write rate that is permitted for the current role.
	writeQuota uint32
}

// Execute creates a new Aerospike role or updates an existing one.
func (roleCreate aerospikeRoleCreateUpdate) execute(
	client *as.Client, adminPolicy *as.AdminPolicy, logger logger,
	recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	role, err := client.QueryRole(adminPolicy, roleCreate.name)
	isCreate := false

	if err != nil {
		if strings.Contains(err.Error(), roleNotFoundErr) {
			isCreate = true
		} else {
			// Failure to query for the role.
			return fmt.Errorf(
				"query role %s: %w", roleCreate.name, err,
			)
		}
	}

	if isCreate {
		var errorCreate error
		if errorCreate = roleCreate.createRole(client, adminPolicy, logger, recorder, aeroCluster); errorCreate != nil {
			recorder.Eventf(
				aeroCluster, corev1.EventTypeWarning, "RoleCreateFailed",
				"Failed to create Aerospike role %s", roleCreate.name,
			)
		}

		return errorCreate
	}

	if errorUpdate := roleCreate.updateRole(
		client, adminPolicy, role, logger, recorder, aeroCluster,
	); errorUpdate != nil {
		recorder.Eventf(
			aeroCluster, corev1.EventTypeWarning, "RoleUpdateFailed",
			"Failed to update Aerospike role %s", roleCreate.name,
		)

		return errorUpdate
	}

	return nil
}

// createRole creates a new Aerospike role.
func (roleCreate aerospikeRoleCreateUpdate) createRole(
	client *as.Client, adminPolicy *as.AdminPolicy, logger logger,
	recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	logger.Info("Creating role", "roleName", roleCreate.name)

	aerospikePrivileges, err := privilegeStringToAerospikePrivilege(roleCreate.privileges)
	if err != nil {
		return fmt.Errorf("create role %s: %w", roleCreate.name, err)
	}

	if err = client.CreateRole(
		adminPolicy, roleCreate.name, aerospikePrivileges, roleCreate.whitelist,
		roleCreate.readQuota, roleCreate.writeQuota,
	); err != nil {
		return fmt.Errorf("create role %s: %w", roleCreate.name, err)
	}

	logger.Info("Created role", "roleName", roleCreate.name)
	recorder.Eventf(
		aeroCluster, corev1.EventTypeNormal, "RoleCreated",
		"Created Aerospike role %s", roleCreate.name,
	)

	return nil
}

// updateRole updates an existing Aerospike role.
func (roleCreate aerospikeRoleCreateUpdate) updateRole(
	client *as.Client, adminPolicy *as.AdminPolicy, role *as.Role,
	logger logger, recorder record.EventRecorder,
	aeroCluster *asdbv1.AerospikeCluster,
) error {
	// Update the role.
	logger.Info("Updating role", "roleName", roleCreate.name)

	// Find the privileges to drop.
	currentPrivileges, err := AerospikePrivilegeToPrivilegeString(role.Privileges)
	if err != nil {
		return fmt.Errorf("update role %s: %w", roleCreate.name, err)
	}

	desiredPrivileges := roleCreate.privileges
	privilegesToRevoke := SliceSubtract(currentPrivileges, desiredPrivileges)
	privilegesToGrant := SliceSubtract(desiredPrivileges, currentPrivileges)

	if len(privilegesToRevoke) > 0 {
		aerospikePrivileges, err := privilegeStringToAerospikePrivilege(privilegesToRevoke)
		if err != nil {
			return fmt.Errorf("update role %s: %w", roleCreate.name, err)
		}

		if err := client.RevokePrivileges(
			adminPolicy, roleCreate.name, aerospikePrivileges,
		); err != nil {
			return fmt.Errorf(
				"revoke privileges for role %s: %w", roleCreate.name,
				err,
			)
		}

		logger.Info(
			"Revoked privileges for role", "roleName", roleCreate.name,
			"privileges", privilegesToRevoke,
		)
	}

	if len(privilegesToGrant) > 0 {
		aerospikePrivileges, err := privilegeStringToAerospikePrivilege(privilegesToGrant)
		if err != nil {
			return fmt.Errorf("update role %s: %w", roleCreate.name, err)
		}

		if err := client.GrantPrivileges(
			adminPolicy, roleCreate.name, aerospikePrivileges,
		); err != nil {
			return fmt.Errorf(
				"grant privileges for role %s: %w", roleCreate.name,
				err,
			)
		}

		logger.Info(
			"Granted privileges to role", "roleName", roleCreate.name,
			"privileges", privilegesToGrant,
		)
	}

	if !reflect.DeepEqual(role.Whitelist, roleCreate.whitelist) {
		// Set whitelist.
		if err := client.SetWhitelist(
			adminPolicy, roleCreate.name, roleCreate.whitelist,
		); err != nil {
			return fmt.Errorf(
				"set whitelist for role %s: %w", roleCreate.name, err,
			)
		}
	}

	if role.ReadQuota != roleCreate.readQuota || role.WriteQuota != roleCreate.writeQuota {
		if err := client.SetQuotas(
			adminPolicy, roleCreate.name, roleCreate.readQuota, roleCreate.writeQuota,
		); err != nil {
			return fmt.Errorf(
				"set quotas for role %s: %w", roleCreate.name, err,
			)
		}
	}

	logger.Info("Updated role", "roleName", roleCreate.name)
	recorder.Eventf(
		aeroCluster, corev1.EventTypeNormal, "RoleUpdated",
		"Updated Aerospike role %s", roleCreate.name,
	)

	return nil
}

// aerospikeUserCreateUpdate creates or updates an Aerospike user.
type aerospikeUserCreateUpdate struct {
	// The user's name.
	name string

	// The password to set. Required for create. Optional for update.
	password *string

	// The roles to set for the user. These roles and only these roles will be granted to the user after this operation.
	roles []string
}

// Execute creates a new Aerospike user or updates an existing one.
func (userCreate aerospikeUserCreateUpdate) execute(
	client *as.Client, adminPolicy *as.AdminPolicy, logger logger,
	recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	user, err := client.QueryUser(adminPolicy, userCreate.name)
	isCreate := false

	if err != nil {
		if strings.Contains(err.Error(), userNotFoundErr) {
			isCreate = true
		} else {
			// Failure to query for the user.
			return fmt.Errorf(
				"query user %s: %w", userCreate.name, err,
			)
		}
	}

	if isCreate {
		err := userCreate.createUser(client, adminPolicy, logger, recorder, aeroCluster)
		if err != nil {
			recorder.Eventf(
				aeroCluster, corev1.EventTypeWarning, "UserCreateFailed",
				"Failed to create Aerospike user %s", userCreate.name,
			)
		}

		return err
	}

	if errorUpdate := userCreate.updateUser(
		client, adminPolicy, user, logger, recorder, aeroCluster,
	); errorUpdate != nil {
		recorder.Eventf(
			aeroCluster, corev1.EventTypeWarning, "UserUpdateFailed",
			"Failed to update Aerospike user %s", userCreate.name,
		)

		return errorUpdate
	}

	return nil
}

// createUser creates a new Aerospike user.
func (userCreate aerospikeUserCreateUpdate) createUser(
	client *as.Client, adminPolicy *as.AdminPolicy, logger logger,
	recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	logger.Info("Creating user", "username", userCreate.name)

	if userCreate.password == nil {
		return fmt.Errorf(
			"user %s: password not specified", userCreate.name,
		)
	}

	if err := client.CreateUser(
		adminPolicy, userCreate.name, *userCreate.password, userCreate.roles,
	); err != nil {
		return fmt.Errorf("create user %s: %w", userCreate.name, err)
	}

	logger.Info("Created user", "username", userCreate.name)
	recorder.Eventf(
		aeroCluster, corev1.EventTypeNormal, "UserCreated",
		"Created Aerospike user %s", userCreate.name,
	)

	return nil
}

// updateUser updates an existing Aerospike user.
func (userCreate aerospikeUserCreateUpdate) updateUser(
	client *as.Client, adminPolicy *as.AdminPolicy, user *as.UserRoles,
	logger logger, recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	// Update the user.
	logger.Info("Updating user", "username", userCreate.name)

	if userCreate.password != nil {
		logger.Info("Updating password for user", "username", userCreate.name)

		err := client.ChangePassword(
			adminPolicy, userCreate.name, *userCreate.password,
		)

		switch {
		case err == nil:
			logger.Info("Updated password for user", "username", userCreate.name)
		case isPasswordAlreadyDisabled(*userCreate.password, err):
			logger.Info("Password login is already disabled for user", "username", userCreate.name)
		default:
			return fmt.Errorf(
				"update password for user %s: %w", userCreate.name, err,
			)
		}
	}

	// Find the roles to grant and revoke.
	currentRoles := user.Roles
	desiredRoles := userCreate.roles
	rolesToRevoke := SliceSubtract(currentRoles, desiredRoles)
	rolesToGrant := SliceSubtract(desiredRoles, currentRoles)

	if len(rolesToRevoke) > 0 {
		if err := client.RevokeRoles(adminPolicy, userCreate.name, rolesToRevoke); err != nil {
			return fmt.Errorf(
				"revoke roles for user %s: %w", userCreate.name, err,
			)
		}

		logger.Info(
			"Revoked roles for user", "username", userCreate.name, "roles",
			rolesToRevoke,
		)
	}

	if len(rolesToGrant) > 0 {
		if err := client.GrantRoles(adminPolicy, userCreate.name, rolesToGrant); err != nil {
			return fmt.Errorf(
				"grant roles for user %s: %w", userCreate.name, err,
			)
		}

		logger.Info(
			"Granted roles to user", "username", userCreate.name, "roles",
			rolesToGrant,
		)
	}

	logger.Info("Updated user", "username", userCreate.name)
	recorder.Eventf(
		aeroCluster, corev1.EventTypeNormal, "UserUpdated",
		"Updated Aerospike user %s", userCreate.name,
	)

	return nil
}

// aerospikeUserDrop drops an Aerospike user.
type aerospikeUserDrop struct {
	// The user's name.
	name string
}

// Execute implements dropping the user.
func (userDrop aerospikeUserDrop) execute(
	client *as.Client, adminPolicy *as.AdminPolicy, logger logger,
	recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	logger.Info("Dropping user", "username", userDrop.name)

	if err := client.DropUser(adminPolicy, userDrop.name); err != nil {
		if !strings.Contains(err.Error(), userNotFoundErr) {
			// Failure to drop for the user.
			return fmt.Errorf("drop user %s: %w", userDrop.name, err)
		}
	}

	logger.Info("Dropped user", "username", userDrop.name)
	recorder.Eventf(
		aeroCluster, corev1.EventTypeNormal, "UserDeleted",
		"Deleted Aerospike user %s", userDrop.name,
	)

	return nil
}

// aerospikeRoleDrop drops an Aerospike role.
type aerospikeRoleDrop struct {
	// The role's name.
	name string
}

// Execute implements dropping the role.
func (roleDrop aerospikeRoleDrop) execute(
	client *as.Client, adminPolicy *as.AdminPolicy, logger logger,
	recorder record.EventRecorder, aeroCluster *asdbv1.AerospikeCluster,
) error {
	logger.Info("Dropping role", "role", roleDrop.name)

	if err := client.DropRole(adminPolicy, roleDrop.name); err != nil {
		if !strings.Contains(err.Error(), roleNotFoundErr) {
			// Failure to drop for the role.
			return fmt.Errorf("drop role %s: %w", roleDrop.name, err)
		}
	}

	logger.Info("Dropped role", "role", roleDrop.name)
	recorder.Eventf(
		aeroCluster, corev1.EventTypeNormal, "RoleDeleted",
		"Deleted Aerospike role %s", roleDrop.name,
	)

	return nil
}

// SliceSubtract removes elements of slice2 from slice1 and returns the result.
func SliceSubtract(slice1, slice2 []string) []string {
	var result []string

	for _, s1 := range slice1 {
		found := false

		for _, toSubtract := range slice2 {
			if s1 == toSubtract {
				found = true
				break
			}
		}

		if !found {
			// s1 not found. Should be retained.
			result = append(result, s1)
		}
	}

	return result
}
