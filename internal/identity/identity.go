// Package identity holds the vocabulary that sign-in, service tokens and node certificates share:
// roles, the accounts they apply to, and the caller they describe.
//
// It imports nothing from Tasch, so internal/auth can use internal/oidc and internal/tokens without
// an import cycle. Wiring: internal/auth replaces its Principal with Identity, and each RPC asks
// Has(role, account) instead of comparing roles.
package identity

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Role is what a caller may do. Viewer, user, operator and admin each include the ones before it.
// Worker stands apart: it is for nodes, and neither includes nor is included in another.
type Role string

const (
	RoleViewer   Role = "viewer"
	RoleUser     Role = "user"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
	RoleWorker   Role = "worker"
)

// AllAccounts stands for the whole cluster. It has to be written out: a forgotten account list must
// not turn into access to everything.
const AllAccounts = "*"

var ranks = map[Role]int{RoleViewer: 1, RoleUser: 2, RoleOperator: 3, RoleAdmin: 4}

// Valid reports whether r is a known role. Roles are case-sensitive.
func (r Role) Valid() bool { return r == RoleWorker || ranks[r] > 0 }

// includes reports whether holding r is enough where want is required.
func (r Role) includes(want Role) bool {
	if r == RoleWorker || want == RoleWorker {
		return r == want
	}
	return ranks[want] > 0 && ranks[r] >= ranks[want]
}

// Grant is a role within one account, or within AllAccounts.
type Grant struct {
	Role    Role
	Account string
}

// NewGrants builds one grant per account. A worker takes no accounts; every other role needs some.
func NewGrants(role Role, accounts []string) ([]Grant, error) {
	if !role.Valid() {
		return nil, fmt.Errorf("unknown role %q; use viewer, user, operator, admin or worker", role)
	}
	if role == RoleWorker {
		if len(accounts) > 0 {
			return nil, errors.New("the worker role does not take accounts")
		}
		return []Grant{{role, AllAccounts}}, nil
	}
	if len(accounts) == 0 {
		return nil, fmt.Errorf("role %s needs at least one account, or %q for the whole cluster", role, AllAccounts)
	}
	if len(accounts) > 1 && slices.Contains(accounts, AllAccounts) {
		return nil, fmt.Errorf("%q already covers every account; remove the others", AllAccounts)
	}
	grants := make([]Grant, 0, len(accounts))
	for _, a := range accounts {
		if a == "" || strings.TrimSpace(a) != a {
			return nil, fmt.Errorf("invalid account name %q", a)
		}
		grants = append(grants, Grant{role, a})
	}
	return grants, nil
}

// Names of callers that are not people carry these prefixes, so that a person whose provider lets
// them choose a user name cannot take the name, and with it the jobs, of a service or a node.
const (
	ServicePrefix = "token:"
	NodePrefix    = "node:"
)

// Identity is an authenticated caller.
type Identity struct {
	// Name owns jobs and appears in the audit log.
	Name string
	// Subject is the stable identifier behind Name: the provider's sub claim, or a token ID.
	Subject string
	// Grants are kept apart on purpose. Merging them into one role and one account list would make
	// an operator of one account who may view a second an operator of both.
	Grants []Grant
	// Expires is when the credential stops being valid. A long-lived stream must end then.
	Expires time.Time
}

// Has reports whether the caller holds at least role in account. Pass AllAccounts for actions on the
// whole cluster. Nested accounts are not resolved here; internal/policy knows the tree.
func (i *Identity) Has(role Role, account string) bool {
	if i == nil || account == "" {
		return false
	}
	return slices.ContainsFunc(i.Grants, func(g Grant) bool {
		return g.Role.includes(role) && (g.Account == AllAccounts || g.Account == account)
	})
}

// CheckUserName refuses names a person may not have: reserved ones, and any that could disguise
// themselves in a terminal or a log.
func CheckUserName(name string) error {
	lower := strings.ToLower(name)
	switch {
	case name == "" || len(name) > 256:
		return errors.New("the user name must have 1 to 256 bytes")
	case strings.TrimSpace(name) != name || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }):
		return fmt.Errorf("the user name %q contains spaces around it or characters that cannot be displayed", name)
	case lower == "anonymous" || strings.HasPrefix(lower, ServicePrefix) || strings.HasPrefix(lower, NodePrefix):
		return fmt.Errorf("the user name %q is reserved", name)
	}
	return nil
}
