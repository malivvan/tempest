package cluster

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/malivvan/tempest/internal/raft"
	"github.com/malivvan/tempest/internal/testify/require"

	"github.com/malivvan/tempest"
)

// startLedgerdCluster forms an n-node cluster whose stores record a ledger log, so
// the replicas can be compared event by event.
func startLedgerdCluster(t *testing.T, n int) []*Node {
	t.Helper()
	addrs := make([]string, n)
	for i := range addrs {
		addrs[i] = freeAddr(t)
	}
	nodes := make([]*Node, n)
	for i := range nodes {
		id := raft.ServerID("node-" + string(rune('1'+i)))
		cfg := testConfig(id, addrs[i], i == 0, t)

		cfg.StoreOpts.Ledger = tempest.LedgerAll
		node, err := Open(context.Background(), cfg)
		require.NoError(t, err)
		nodes[i] = node
	}
	leader := waitLeader(t, nodes[0])
	for i := 1; i < n; i++ {
		require.NoError(t, leader.Join(raft.ServerID("node-"+string(rune('1'+i))), raft.ServerAddress(addrs[i])))
	}
	_ = waitLeader(t, nodes...)
	return nodes
}

// TestLedgerCoversEveryReplica pins the ledger on every replica: the leader
// stamps the command instant and each replica pins its ledger clock while
// applying it, so every node records the same number of events. The signatures
// differ by design: every node signs with its own account identity, so the
// chain tips are per-database.
func TestLedgerCoversEveryReplica(t *testing.T) {
	ctx := context.Background()
	nodes := startLedgerdCluster(t, 2)
	defer closeAll(nodes...)
	leader := waitLeader(t, nodes...)

	require.NoError(t, leader.Record().Save(ctx, &testUser{ID: "u1", Name: "alice"}))
	waitApplied(t, leader, nodes...)

	type head struct {
		Count uint64
		Tip   string
	}
	heads := make(map[raft.ServerID]head, len(nodes))
	for _, n := range nodes {
		recorder := n.Store().Ledger()
		require.NotNil(t, recorder, "node %s has no ledger recorder", n.cfg.NodeID)
		count, tip, err := recorder.Head()
		require.NoError(t, err)
		heads[n.cfg.NodeID] = head{Count: count, Tip: hex.EncodeToString(tip)}
	}

	require.NotZero(t, heads["node-1"].Count, "the replicated write produced no ledger event")
	require.Equal(t, heads["node-1"].Count, heads["node-2"].Count, "replicas recorded different event counts")
	for _, n := range nodes {
		_, err := n.Store().VerifyLedger()
		require.NoError(t, err, "node %s cannot verify its own ledger", n.cfg.NodeID)
	}
}
