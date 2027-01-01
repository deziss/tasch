package policy

import (
	"slices"

	"github.com/deziss/tasch/internal/config"
)

// AccountsOf returns the accounts a user belongs to directly, in configuration order.
func (p *Policy) AccountsOf(user string) []string { return slices.Clone(p.accountsFor[user]) }

// IsMember reports whether a user belongs to an account directly, not through one above or below it.
func (p *Policy) IsMember(user, account string) bool {
	return account != "" && slices.Contains(p.accountsFor[user], account)
}

// IsWithin reports whether a user belongs to an account or to one beneath it.
func (p *Policy) IsWithin(user, account string) bool {
	for _, member := range p.accountsFor[user] {
		if slices.Contains(p.ancestry(member), account) {
			return true
		}
	}
	return false
}

// Accounts returns every account, in configuration order.
func (p *Policy) Accounts() []config.AccountConfig { return slices.Clone(p.accountList) }

// Partitions returns every partition, in configuration order.
func (p *Policy) Partitions() []config.PartitionConfig { return slices.Clone(p.partitions) }

// MayUsePartition reports whether a user may submit to a partition under at least one account they
// could charge, which is the rule ResolveAccount and ResolvePartition apply to a submission.
func (p *Policy) MayUsePartition(user, partition string) bool {
	part, ok := p.partitionByName[partition]
	if !ok {
		return false
	}
	accounts := p.accountsFor[user]
	if len(accounts) == 0 {
		accounts = []string{""}
	}
	return slices.ContainsFunc(accounts, func(account string) bool {
		return p.checkPartitionAccess(part, user, account) == nil
	})
}
