// Package oidc signs people in through an OpenID Connect provider. It uses only what the standard
// requires, so Entra, Okta, Google and Keycloak all work.
//
// The client obtains an ID token and sends it to the master as a bearer value; the master checks it
// with no call to the provider except for signing keys. An ID token is used rather than an access
// token because the format of access tokens is up to the provider, and some are not readable.
//
// Wiring, master: build one Verifier from the configuration. internal/auth calls Verify for bearer
// values that are not service tokens, and maps ErrUnavailable to codes.Unavailable, ErrNoAccess and
// ErrGroupOverage to codes.PermissionDenied with their text, and the rest to codes.Unauthenticated.
// The text of other errors belongs in the log only. Long-lived streams must end at Identity.Expires.
//
// Wiring, client: an RPC or HTTP route that needs no sign-in tells the client the issuer, client ID
// and scopes. `tasch login` calls Client.LoginBrowser, or LoginDevice with --device, and stores the
// result with Sessions.Save. Every later command gets its token from Sessions.Fresh.
//
// Provider notes:
//   - Entra: register a public client with the redirect address http://localhost and set RedirectHost
//     to "localhost". Put groups in the token, limited to those assigned to the application.
//   - Okta: redirect addresses are compared with their port, so set RedirectPort.
//   - Google: ID tokens carry no groups, so rules name users. Desktop clients have a client secret,
//     which is not confidential, and the device flow needs a second client ID.
//   - Keycloak: add a "groups" mapper to the client; group names start with a slash by default.
package oidc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/deziss/tasch/internal/identity"
)

var (
	// ErrNoAccess means the person is known to the provider but no rule lets them in.
	ErrNoAccess = errors.New("your account has no access to this cluster; ask an administrator to add you or one of your groups")
	// ErrGroupOverage means the provider left the groups out because there were too many.
	ErrGroupOverage = errors.New("you are in more groups than your identity provider puts in a token, so your access cannot be decided; " +
		"ask an administrator to set the Tasch application in Entra to send only the groups assigned to it")
)

// Rule gives a role in some accounts to a group or to one user.
type Rule struct {
	// Group is compared exactly with the entries of the groups claim. Entra sends object IDs.
	Group string
	// User is compared exactly with the user name as Tasch shows it, prefix included. Set Group or
	// User, not both.
	User string
	// Role is viewer, user, operator or admin.
	Role identity.Role
	// Accounts lists where the role applies; identity.AllAccounts is the whole cluster.
	Accounts []string
}

// VerifierConfig configures a Verifier.
type VerifierConfig struct {
	// Issuer is the provider's address, exactly as it appears in its tokens.
	Issuer string
	// ClientIDs are the accepted audiences: usually one, plus that of a separate device client.
	ClientIDs []string
	// Algorithms narrows the accepted signing algorithms. Empty accepts all asymmetric ones.
	Algorithms []string

	// UsernameClaim names the claim that identifies a person; "sub" by default. Jobs belong to this
	// name, so its values must never be reused or be editable by their owner. "email" is accepted
	// only together with email_verified, which Entra does not send.
	UsernameClaim string
	// UsernamePrefix is put before every name, to keep people apart from principals in the
	// configuration file.
	UsernamePrefix string
	// GroupsClaim is "groups" by default.
	GroupsClaim string
	// Rules decide who gets in. Every matching rule counts; with no match there is no access.
	Rules []Rule

	// ClockSkew is the tolerated difference between clocks: one minute by default, at most five.
	ClockSkew time.Duration
	// MaxTokenAge ends a sign-in this long after it was issued even if the provider says later; 24
	// hours by default.
	MaxTokenAge time.Duration

	// HTTPClient reaches the provider. See NewHTTPClient for a private CA.
	HTTPClient *http.Client
	Now        func() time.Time
}

// Verifier turns ID tokens into identities. It is safe for concurrent use.
type Verifier struct {
	p          *provider
	cfg        VerifierConfig
	rules      []compiledRule
	needGroups bool
}

type compiledRule struct {
	group, user string
	grants      []identity.Grant
}

// NewVerifier checks the configuration. It does not contact the provider, so a master starts while
// the provider is down.
func NewVerifier(cfg VerifierConfig) (*Verifier, error) {
	p, err := newProvider(cfg.Issuer, cfg.HTTPClient, cfg.Now)
	if err != nil {
		return nil, err
	}
	if len(cfg.ClientIDs) == 0 || slices.Contains(cfg.ClientIDs, "") {
		return nil, errors.New("a client ID is required; without it, tokens meant for other applications would be accepted")
	}
	for _, alg := range cfg.Algorithms {
		if !slices.Contains(asymmetric, alg) {
			return nil, fmt.Errorf("signing algorithm %q is not accepted; use one of %v", alg, asymmetric)
		}
	}
	if len(cfg.Algorithms) > 0 {
		p.algs = slices.Clone(cfg.Algorithms)
	}
	if cfg.ClockSkew < 0 || cfg.ClockSkew > maxClockSkew {
		return nil, fmt.Errorf("the clock skew must be between 0 and %s", maxClockSkew)
	}
	if cfg.ClockSkew > 0 {
		p.skew = cfg.ClockSkew
	}
	if cfg.MaxTokenAge < 0 {
		return nil, errors.New("the maximum token age cannot be negative")
	}
	if cfg.MaxTokenAge > 0 {
		p.maxAge = cfg.MaxTokenAge
	}
	if cfg.UsernameClaim == "" {
		cfg.UsernameClaim = "sub"
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	cfg.ClientIDs = slices.Clone(cfg.ClientIDs)

	v := &Verifier{p: p, cfg: cfg}
	for i, r := range cfg.Rules {
		if (r.Group == "") == (r.User == "") {
			return nil, fmt.Errorf("rule %d: set either a group or a user", i+1)
		}
		if r.Role == identity.RoleWorker {
			return nil, fmt.Errorf("rule %d: the worker role is for nodes, not people", i+1)
		}
		grants, err := identity.NewGrants(r.Role, r.Accounts)
		if err != nil {
			return nil, fmt.Errorf("rule %d: %w", i+1, err)
		}
		v.rules = append(v.rules, compiledRule{r.Group, r.User, grants})
		v.needGroups = v.needGroups || r.Group != ""
	}
	if len(v.rules) == 0 {
		return nil, errors.New("at least one rule is required; without rules nobody gets in")
	}
	return v, nil
}

// Warm fetches the provider's keys ahead of the first request. A failure is worth a log line and no
// more; Verify tries again.
func (v *Verifier) Warm(ctx context.Context) error {
	if err := v.p.refresh(ctx, v.p.hc.Timeout); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return nil
}

// Verify checks an ID token and decides what its holder may do.
func (v *Verifier) Verify(ctx context.Context, raw string) (*identity.Identity, error) {
	tok, err := v.p.check(ctx, raw, v.cfg.ClientIDs)
	if err != nil {
		return nil, err
	}
	name, err := v.username(tok.claims)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidToken, err)
	}
	groups, err := v.groups(tok.claims)
	if err != nil {
		return nil, err
	}
	var grants []identity.Grant
	for _, r := range v.rules {
		if (r.user != "" && r.user == name) || (r.group != "" && slices.Contains(groups, r.group)) {
			for _, g := range r.grants {
				if !slices.Contains(grants, g) {
					grants = append(grants, g)
				}
			}
		}
	}
	if len(grants) == 0 {
		return nil, ErrNoAccess
	}
	return &identity.Identity{Name: name, Subject: tok.Subject, Grants: grants, Expires: tok.expires}, nil
}

func (v *Verifier) username(claims map[string]any) (string, error) {
	value, _ := claims[v.cfg.UsernameClaim].(string)
	if value == "" {
		return "", fmt.Errorf("the token has no %q claim to take the user name from", v.cfg.UsernameClaim)
	}
	if v.cfg.UsernameClaim == "email" {
		// At some providers anyone can enter any address, including a colleague's.
		if ok := claims["email_verified"]; ok != true && ok != "true" {
			return "", errors.New("the provider does not confirm that the email address is the user's own")
		}
	}
	name := v.cfg.UsernamePrefix + value
	return name, identity.CheckUserName(name)
}

func (v *Verifier) groups(claims map[string]any) ([]string, error) {
	if !v.needGroups {
		return nil, nil
	}
	// Above its limit Entra sends a link instead of the groups. Following it would need a Microsoft
	// API and an address taken from the token, and ignoring it would silently drop access.
	names, _ := claims["_claim_names"].(map[string]any)
	_, linked := names[v.cfg.GroupsClaim]
	if has := claims["hasgroups"]; linked || has == true || has == "true" {
		return nil, ErrGroupOverage
	}
	switch value := claims[v.cfg.GroupsClaim].(type) {
	case nil:
		return nil, nil
	case string:
		return []string{value}, nil
	case []any:
		groups := make([]string, 0, len(value))
		for _, g := range value {
			s, ok := g.(string)
			if !ok {
				return nil, fmt.Errorf("%w: the %q claim is not a list of names", ErrInvalidToken, v.cfg.GroupsClaim)
			}
			groups = append(groups, s)
		}
		return groups, nil
	}
	return nil, fmt.Errorf("%w: the %q claim is not a list of names", ErrInvalidToken, v.cfg.GroupsClaim)
}
