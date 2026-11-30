package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"

	eventstore "github.com/malivvan/tempest/store/events"
)

func TestClusterEventsReplicates(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitLeader(t, nodes...)

	// The leader fixes the timestamp once; every replica writes the same frame.
	at := time.Now()
	seq, err := leader.Events().Append("events", []byte("first"), eventstore.AppendOptions{Kind: "k", Key: "key", At: at})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seq)
	waitApplied(t, leader, nodes...)

	for _, node := range nodes {
		entries, err := node.storeHandle().Events().Stream("events").Read(context.Background(), 0, 0)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, uint64(0), entries[0].Seq)
		require.Equal(t, "first", string(entries[0].Payload))
		require.Equal(t, "k", entries[0].Kind)
		require.Equal(t, "key", entries[0].Key)
		require.True(t, entries[0].At.Equal(at), "replicas must store the leader's timestamp")
	}

	// Trim replicates the watermark with the same result everywhere.
	removed, err := leader.Events().Trim("events", 1)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	waitApplied(t, leader, nodes...)
	for _, node := range nodes {
		_, err := node.storeHandle().Events().Stream("events").Read(context.Background(), 0, 0)
		require.ErrorIs(t, err, eventstore.ErrTrimmed)
	}
}

func TestClusterEventsFollowerRejectsAppend(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitLeader(t, nodes...)
	follower := followerOf(t, leader, nodes)

	_, err := follower.Events().Append("events", []byte("nope"), eventstore.AppendOptions{})
	require.ErrorIs(t, err, ErrNotLeader)
}
