package cluster

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/malivvan/tempest/internal/raft"
	"github.com/malivvan/tempest/internal/raft/hclog"
)

func TestRaftConfigDefaultsToClusterLogger(t *testing.T) {
	n := &Node{cfg: Config{NodeID: "node-1"}}

	cfg, logWriter := n.raftConfig()

	require.Equal(t, raft.ServerID("node-1"), cfg.LocalID)
	require.Equal(t, io.Discard, logWriter)
	require.Equal(t, io.Discard, cfg.LogOutput)
	require.Equal(t, "INFO", cfg.LogLevel)
	require.Equal(t, "cluster", cfg.LoggerName)
	require.Nil(t, cfg.Logger)
}

func TestRaftConfigUsesConfiguredOutput(t *testing.T) {
	var buf bytes.Buffer
	n := &Node{cfg: Config{NodeID: "node-1", LogOutput: &buf}}

	cfg, logWriter := n.raftConfig()

	require.Equal(t, &buf, logWriter)
	require.Equal(t, &buf, cfg.LogOutput)
	require.Equal(t, "INFO", cfg.LogLevel)
	require.Equal(t, "cluster", cfg.LoggerName)
}

func TestRaftConfigDoesNotMutateCallerConfig(t *testing.T) {
	callerOutput := &bytes.Buffer{}
	supplied := raft.DefaultConfig()
	supplied.LocalID = "original"
	supplied.LogLevel = "DEBUG"
	supplied.LogOutput = callerOutput
	supplied.HeartbeatTimeout = 345 * time.Millisecond
	before := *supplied

	var clusterOutput bytes.Buffer
	n := &Node{cfg: Config{
		NodeID:     "node-1",
		LogOutput:  &clusterOutput,
		RaftConfig: supplied,
	}}

	cfg, logWriter := n.raftConfig()

	require.NotSame(t, supplied, cfg, "cluster must copy the caller's config")
	require.Equal(t, before, *supplied, "cluster must not mutate the caller's config")
	require.Equal(t, raft.ServerID("node-1"), cfg.LocalID)
	require.Equal(t, "INFO", cfg.LogLevel)
	require.Equal(t, "cluster", cfg.LoggerName)
	require.Equal(t, &clusterOutput, logWriter)
	require.Equal(t, &clusterOutput, cfg.LogOutput)
}

func TestRaftConfigKeepsCallerLogger(t *testing.T) {
	logger := hclog.NewNullLogger()
	supplied := raft.DefaultConfig()
	supplied.Logger = logger
	supplied.LogLevel = "DEBUG"
	supplied.LogOutput = io.Discard

	n := &Node{cfg: Config{NodeID: "node-1", RaftConfig: supplied}}

	cfg, _ := n.raftConfig()

	require.Equal(t, logger, cfg.Logger, "a caller-supplied logger takes precedence")
	require.Equal(t, "DEBUG", cfg.LogLevel, "the caller's level is left alone")
	require.Equal(t, io.Discard, cfg.LogOutput, "the caller's output is left alone")
	require.Empty(t, cfg.LoggerName, "cluster does not name a caller-supplied logger")
}

func TestRaftLoggerNameAndLevelFromNode(t *testing.T) {
	var buf bytes.Buffer
	cfg := testConfig("node-1", freeAddr(t), true, t)
	cfg.LogOutput = &buf
	// A DEBUG level on the caller's config must not lower the cluster logger.
	if cfg.RaftConfig != nil {
		cfg.RaftConfig.LogLevel = "DEBUG"
	}

	node, err := Open(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), "cluster:") {
		if time.Now().After(deadline) {
			t.Fatalf("raft logger did not write to the configured output: %q", buf.String())
		}
		time.Sleep(time.Millisecond)
	}

	out := buf.String()
	require.Contains(t, out, "[INFO]  cluster:", "the log line must carry the cluster logger name")
	require.NotContains(t, out, "[DEBUG]", "the cluster logger must stay at info level")
}

func TestLogfStillUsesConfigOutput(t *testing.T) {
	var buf bytes.Buffer
	n := &Node{cfg: Config{LogOutput: &buf}}
	n.logf("value %d", 7)
	require.Equal(t, "value 7\n", buf.String())
}
