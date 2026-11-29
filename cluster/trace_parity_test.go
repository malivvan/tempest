package cluster

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/require"

	"github.com/malivvan/tempest"
)

// startTracedCluster forms an n-node cluster whose stores record a trace log, so
// the replicas can be compared event by event.
func startTracedCluster(t *testing.T, n int) []*Node {
	t.Helper()
	addrs := make([]string, n)
	for i := range addrs {
		addrs[i] = freeAddr(t)
	}
	nodes := make([]*Node, n)
	for i := range nodes {
		id := raft.ServerID("node-" + string(rune('1'+i)))
		cfg := testConfig(id, addrs[i], i == 0, t)
		cfg.StoreOpts.NoTrace = false
		cfg.StoreOpts.Trace = tempest.TraceAll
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

// TestTraceHeadsIdentical pins the ledgers to each other: the leader stamps the
// command instant and every replica pins its ledger clock while applying it, so
// both nodes sign the same event and end with the same chain head.
func TestTraceHeadsIdentical(t *testing.T) {
	ctx := context.Background()
	nodes := startTracedCluster(t, 2)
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
		recorder := n.Store().Trace()
		require.NotNil(t, recorder, "node %s has no trace recorder", n.cfg.NodeID)
		count, tip, err := recorder.Head()
		require.NoError(t, err)
		heads[n.cfg.NodeID] = head{Count: count, Tip: hex.EncodeToString(tip)}
	}

	require.NotZero(t, heads["node-1"].Count, "the replicated write produced no trace event")
	require.Equal(t, heads["node-1"], heads["node-2"], "replicas signed different trace heads")
}
