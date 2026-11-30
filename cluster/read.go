package cluster

import (
	"context"
	"fmt"
	"time"

	"github.com/malivvan/tempest/internal/raft"

	"github.com/malivvan/tempest"
)

// ReadConsistency selects how much a read coordinates with the cluster.
type ReadConsistency int

const (
	// ReadLocal serves the read from this node's replica without contacting the
	// leader. It is the default and may be stale on a follower.
	ReadLocal ReadConsistency = iota

	// ReadIndex requires this node to be the leader, confirms that leadership
	// with a quorum round-trip, and waits until every entry committed before the
	// read has been applied. The read therefore includes the leader's committed
	// writes, which ReadLocal does not guarantee on a follower.
	ReadIndex

	// ReadLeader is ReadIndex under the name a caller uses when it means "the
	// leader's committed state" rather than "the log index I observed".
	ReadLeader
)

// String returns the name of the consistency level.
func (c ReadConsistency) String() string {
	switch c {
	case ReadLocal:
		return "local"
	case ReadIndex:
		return "index"
	case ReadLeader:
		return "leader"
	}
	return fmt.Sprintf("ReadConsistency(%d)", int(c))
}

// ReadBarrier enforces a read's consistency before the caller reads the store.
//
// ReadLocal returns immediately. ReadIndex and ReadLeader require this node to be
// the leader (ErrNotLeader otherwise, so a caller can redirect with Leader()),
// prove that leadership with a quorum round-trip, and wait for the entries
// committed before the read to be applied. The context's deadline bounds the
// wait, so a partitioned leader reports the timeout instead of blocking forever.
func (n *Node) ReadBarrier(ctx context.Context, c ReadConsistency) error {
	if n == nil || n.raft == nil {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == ReadLocal {
		return nil
	}
	if state := n.raft.State(); state != raft.Leader {
		return fmt.Errorf("%w: this node is %s", ErrNotLeader, state)
	}
	if err := n.raft.VerifyLeader().Error(); err != nil {
		return fmt.Errorf("%w: %v", ErrNotLeader, err)
	}
	timeout := n.cfg.applyTimeout()
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout = remaining
		}
	}
	if timeout <= 0 {
		return context.DeadlineExceeded
	}
	return n.raft.Barrier(timeout).Error()
}

// Query is the read-only facade over the replicated store. It never proposes a
// write: each read first enforces its consistency level and only then hands out
// the local store to read through, so a caller that asked to see the leader's
// commits cannot silently read a stale follower replica.
//
// The write path stays on the node's per-store facades (Node.Record(),
// Node.Series(), …); this type is the read side of the same views.
type Query struct {
	node        *Node
	consistency ReadConsistency
}

// Query returns a read-only facade with ReadLocal consistency.
func (n *Node) Query() *Query {
	return &Query{node: n}
}

// WithConsistency returns a copy of the facade with the given level.
func (q *Query) WithConsistency(c ReadConsistency) *Query {
	if q == nil {
		return nil
	}
	clone := *q
	clone.consistency = c
	return &clone
}

// Consistency reports the level the facade enforces.
func (q *Query) Consistency() ReadConsistency {
	if q == nil {
		return ReadLocal
	}
	return q.consistency
}

// ReadBarrier enforces the facade's consistency level.
func (q *Query) ReadBarrier(ctx context.Context) error {
	if q == nil || q.node == nil {
		return ErrClosed
	}
	return q.node.ReadBarrier(ctx, q.consistency)
}

// Store enforces the consistency level and returns the store to read through.
// An error means the read must not be served: a closed node, or a node that is
// not the leader for ReadIndex/ReadLeader.
func (q *Query) Store(ctx context.Context) (*tempest.Store, error) {
	if err := q.ReadBarrier(ctx); err != nil {
		return nil, err
	}
	store := q.node.Store()
	if store == nil {
		return nil, ErrClosed
	}
	return store, nil
}

// Leader reports the current leader address and id.
func (q *Query) Leader() (raft.ServerAddress, raft.ServerID) {
	if q == nil || q.node == nil {
		return "", ""
	}
	return q.node.Leader()
}

// AppliedIndex reports the highest raft log index applied locally.
func (q *Query) AppliedIndex() uint64 {
	if q == nil || q.node == nil {
		return 0
	}
	return q.node.AppliedIndex()
}
