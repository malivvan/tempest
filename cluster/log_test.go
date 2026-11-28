package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	logstore "github.com/malivvan/tempest/store/log"
)

func TestClusterLogReplicates(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitLeader(t, nodes...)

	// The leader fixes the timestamp once; every replica writes the same frame.
	at := time.Now()
	seq, err := leader.Log().Append("events", []byte("first"), logstore.AppendOptions{Kind: "k", Key: "key", At: at})
	require.NoError(t, err)
	require.Equal(t, uint64(0), seq)
	waitApplied(t, leader, nodes...)

	for _, node := range nodes {
		entries, err := node.storeHandle().Logs().Log("events").Read(context.Background(), 0, 0)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, uint64(0), entries[0].Seq)
		require.Equal(t, "first", string(entries[0].Payload))
		require.Equal(t, "k", entries[0].Kind)
		require.Equal(t, "key", entries[0].Key)
		require.True(t, entries[0].At.Equal(at), "replicas must store the leader's timestamp")
	}

	// Trim replicates the watermark with the same result everywhere.
	removed, err := leader.Log().Trim("events", 1)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	waitApplied(t, leader, nodes...)
	for _, node := range nodes {
		_, err := node.storeHandle().Logs().Log("events").Read(context.Background(), 0, 0)
		require.ErrorIs(t, err, logstore.ErrTrimmed)
	}
}

func TestClusterLogFollowerRejectsAppend(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitLeader(t, nodes...)
	follower := followerOf(t, leader, nodes)

	_, err := follower.Log().Append("events", []byte("nope"), logstore.AppendOptions{})
	require.ErrorIs(t, err, ErrNotLeader)
}
