package identity

import "testing"

func TestGrantsDoNotLeakBetweenAccounts(t *testing.T) {
	// The case that a single "highest role" would get wrong.
	id := &Identity{Grants: []Grant{{RoleOperator, "ml"}, {RoleViewer, "finance"}}}
	for _, c := range []struct {
		role    Role
		account string
		want    bool
	}{
		{RoleOperator, "ml", true},
		{RoleUser, "ml", true},
		{RoleAdmin, "ml", false},
		{RoleViewer, "finance", true},
		{RoleUser, "finance", false},
		{RoleViewer, "other", false},
		{RoleViewer, AllAccounts, false},
		{RoleViewer, "", false},
		{RoleWorker, "ml", false},
		{Role("root"), "ml", false},
		{Role(""), "ml", false},
	} {
		if got := id.Has(c.role, c.account); got != c.want {
			t.Errorf("Has(%q, %q) = %v, want %v", c.role, c.account, got, c.want)
		}
	}
}

func TestClusterWideGrant(t *testing.T) {
	id := &Identity{Grants: []Grant{{RoleAdmin, AllAccounts}}}
	if !id.Has(RoleAdmin, AllAccounts) || !id.Has(RoleUser, "ml") {
		t.Error("a cluster-wide admin was refused")
	}
	if id.Has(RoleWorker, AllAccounts) {
		t.Error("an admin counts as a worker; the node RPCs need their own decision")
	}
}

func TestWorkerStandsApart(t *testing.T) {
	grants, err := NewGrants(RoleWorker, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := &Identity{Grants: grants}
	if !id.Has(RoleWorker, AllAccounts) {
		t.Error("a worker does not count as a worker")
	}
	if id.Has(RoleViewer, "ml") {
		t.Error("a worker may read jobs")
	}
}

func TestNothingGrantsNothing(t *testing.T) {
	var none *Identity
	if none.Has(RoleViewer, "ml") || (&Identity{}).Has(RoleViewer, "ml") {
		t.Error("an identity without grants was allowed")
	}
	if (&Identity{Grants: []Grant{{"", "ml"}}}).Has("", "ml") {
		t.Error("an empty role matched an empty role")
	}
}

func TestNewGrants(t *testing.T) {
	for _, c := range []struct {
		name     string
		role     Role
		accounts []string
		ok       bool
	}{
		{"one account", RoleUser, []string{"ml"}, true},
		{"everywhere", RoleAdmin, []string{AllAccounts}, true},
		{"worker", RoleWorker, nil, true},
		{"worker with an account", RoleWorker, []string{"ml"}, false},
		{"no accounts must not mean all", RoleAdmin, nil, false},
		{"empty account", RoleUser, []string{""}, false},
		{"all mixed with one", RoleUser, []string{"ml", AllAccounts}, false},
		{"unknown role", Role("root"), []string{"ml"}, false},
		{"wrong case", Role("Admin"), []string{"ml"}, false},
	} {
		if g, err := NewGrants(c.role, c.accounts); (err == nil) != c.ok {
			t.Errorf("%s: NewGrants = %v, %v", c.name, g, err)
		}
	}
}

func TestReservedNames(t *testing.T) {
	for name, ok := range map[string]bool{
		"bob@example.com": true, "auth0|123": true, "f:1:bob": true,
		"": false, "token:ci": false, "node:gpu1": false, "Token:ci": false,
		" bob": false, "bob\nadmin": false, "bob\u202e": false, "anonymous": false,
	} {
		if err := CheckUserName(name); (err == nil) != ok {
			t.Errorf("CheckUserName(%q) = %v", name, err)
		}
	}
}
