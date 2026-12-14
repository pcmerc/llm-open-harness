// Package auth implements identity (OIDC SSO, API keys, login sessions) and
// role-based access control.
package auth

// Role names. Keep in sync with config validation.
const (
	RoleAdmin    = "admin"
	RoleOperator = "operator"
	RoleViewer   = "viewer"
)

// Permission is a capability checked by API handlers.
type Permission string

const (
	PermModelsList      Permission = "models:list"
	PermSessionCreate   Permission = "session:create"
	PermSessionReadOwn  Permission = "session:read:own"
	PermSessionReadAll  Permission = "session:read:all"
	PermSessionRunOwn   Permission = "session:run:own"
	PermSessionDelete   Permission = "session:delete:own"
	PermApprovalOwn     Permission = "approval:decide:own"
	PermApprovalAll     Permission = "approval:decide:all"
	PermAPIKeysOwn      Permission = "apikeys:manage:own"
	PermUsersManage     Permission = "users:manage"
	PermAuditRead       Permission = "audit:read"
	PermSessionAdminAll Permission = "session:admin:all"
)

var rolePerms = map[string]map[Permission]bool{
	RoleViewer: set(PermModelsList, PermSessionReadOwn, PermAPIKeysOwn),
	RoleOperator: set(PermModelsList, PermSessionCreate, PermSessionReadOwn, PermSessionRunOwn,
		PermSessionDelete, PermApprovalOwn, PermAPIKeysOwn),
	RoleAdmin: set(PermModelsList, PermSessionCreate, PermSessionReadOwn, PermSessionRunOwn,
		PermSessionDelete, PermApprovalOwn, PermAPIKeysOwn, PermSessionReadAll, PermApprovalAll,
		PermUsersManage, PermAuditRead, PermSessionAdminAll),
}

func set(ps ...Permission) map[Permission]bool {
	m := make(map[Permission]bool, len(ps))
	for _, p := range ps {
		m[p] = true
	}
	return m
}

// Can reports whether role has permission p. Unknown roles have nothing.
func Can(role string, p Permission) bool { return rolePerms[role][p] }

// ValidRole reports whether r is a known role.
func ValidRole(r string) bool { _, ok := rolePerms[r]; return ok }
