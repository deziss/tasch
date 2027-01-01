package policy

import (
	"testing"

	"github.com/deziss/tasch/internal/config"
)

func TestMembership(t *testing.T) {
	p, err := New(&config.Config{Accounts: []config.AccountConfig{
		{Name: "company", Users: []string{"carol"}},
		{Name: "research", Parent: "company", Users: []string{"alice"}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		user, account  string
		member, within bool
	}{
		{"alice", "research", true, true},
		{"alice", "company", false, true},
		{"carol", "company", true, true},
		{"carol", "research", false, false},
		{"alice", "", false, false},
		{"stranger", "", false, false},
	} {
		if got := p.IsMember(tc.user, tc.account); got != tc.member {
			t.Errorf("IsMember(%q, %q) = %v", tc.user, tc.account, got)
		}
		if got := p.IsWithin(tc.user, tc.account); got != tc.within {
			t.Errorf("IsWithin(%q, %q) = %v", tc.user, tc.account, got)
		}
	}
}
