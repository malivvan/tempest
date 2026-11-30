package cluster

import (
	"context"
	"testing"

	"github.com/malivvan/tempest/internal/testify/require"
)

// TestReadLocalDefaultStale pins the default: a node that is not the leader still
// serves a local read, while a consistency level that needs the leader refuses
// instead of quietly serving a stale replica.
func TestReadLocalDefaultStale(t *testing.T) {
	node, err := Open(context.Background(), testConfig("lonely", freeAddr(t), false, t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	require.Equal(t, ReadLocal, node.Query().Consistency(), "the default level is the local read")
	require.NoError(t, node.ReadBarrier(context.Background(), ReadLocal))

	err = node.ReadBarrier(context.Background(), ReadIndex)
	require.ErrorIs(t, err, ErrNotLeader, "a follower cannot serve a leader-consistency read")
	require.ErrorIs(t, node.ReadBarrier(context.Background(), ReadLeader), ErrNotLeader)
}

// TestReadIndexSeesLeaderWrite pins the guarantee that separates ReadIndex from
// ReadLocal: after a replicated write, the barrier returns only once the write is
// applied, so the read that follows sees it.
func TestReadIndexSeesLeaderWrite(t *testing.T) {
	ctx := context.Background()
	node, err := Open(ctx, testConfig("solo", freeAddr(t), true, t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	require.NotNil(t, waitLeader(t, node))

	require.NoError(t, node.Record().Save(ctx, &testUser{ID: "u1", Name: "alice"}))
	require.NoError(t, node.ReadBarrier(ctx, ReadIndex))

	store, err := node.Query().WithConsistency(ReadIndex).Store(ctx)
	require.NoError(t, err)
	var got testUser
	require.NoError(t, store.Record().One(ctx, "ID", "u1", &got))
	require.Equal(t, "alice", got.Name)

	addr, id := node.Query().Leader()
	require.NotEmpty(t, addr)
	require.NotEmpty(t, id)
	require.NotZero(t, node.Query().AppliedIndex())
}

// TestReadBarrierHonoursCancellation pins that a cancelled context is reported
// rather than ignored, for every level.
func TestReadBarrierHonoursCancellation(t *testing.T) {
	node, err := Open(context.Background(), testConfig("cancelled", freeAddr(t), true, t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })
	require.NotNil(t, waitLeader(t, node))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, node.ReadBarrier(ctx, ReadLocal), context.Canceled)
	require.ErrorIs(t, node.ReadBarrier(ctx, ReadIndex), context.Canceled)

	_, err = node.Query().WithConsistency(ReadIndex).Store(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// TestReadBarrierClosedNode pins the closed-node errors, including a nil node, so
// a caller never reads through a torn-down replica.
func TestReadBarrierClosedNode(t *testing.T) {
	var node *Node
	require.ErrorIs(t, node.ReadBarrier(context.Background(), ReadLocal), ErrClosed)
	require.ErrorIs(t, node.Query().ReadBarrier(context.Background()), ErrClosed)

	_, err := node.Query().Store(context.Background())
	require.ErrorIs(t, err, ErrClosed)
}

// TestReadConsistencyString pins the names used in logs and errors.
func TestReadConsistencyString(t *testing.T) {
	require.Equal(t, "local", ReadLocal.String())
	require.Equal(t, "index", ReadIndex.String())
	require.Equal(t, "leader", ReadLeader.String())
	require.Contains(t, ReadConsistency(42).String(), "42")
}
