package ha

import (
	"testing"

	"github.com/hashicorp/raft"
)

// The other masters can elect a leader and reach this one between its check for existing state and
// its own bootstrap. It is a member by then, so its start must go on.
func TestBootstrapAfterTheLeaderGotThereFirst(t *testing.T) {
	node := newTestCluster(t, 1).nodes[0]
	future := node.raft.GetConfiguration()
	if err := future.Error(); err != nil {
		t.Fatal(err)
	}
	var servers []raft.Server = future.Configuration().Servers
	if err := node.bootstrapWith(servers); err != nil {
		t.Fatalf("bootstrapWith on a node that already has state: %v", err)
	}
}
