package cluster

import (
	"context"
	"time"

	logstore "github.com/malivvan/tempest/store/log"
)

// Log is the replicated write view of the append-only log sub-store.
type Log struct{ n *Node }

// logAppendArg carries everything that decides the stored frame, including the
// timestamp: the sequence is fixed by the replicated order, and the timestamp
// has to be fixed by the command so every replica writes byte-identical frames.
type logAppendArg struct {
	Name    string `json:"name"`
	Payload []byte `json:"payload,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Key     string `json:"key,omitempty"`
	At      int64  `json:"at,omitempty"`
}

// logTrimArg carries a trim watermark.
type logTrimArg struct {
	Name   string `json:"name"`
	Before uint64 `json:"before"`
}

// Log returns the replicated log sub-store.
func (n *Node) Log() *Log {
	if n == nil {
		return nil
	}
	return &Log{n: n}
}

// Append replicates log.Log.Append and returns the sequence number the leader
// assigned. The timestamp is chosen once, on the leader, and travels in the
// command so every replica stores the same frame.
func (l *Log) Append(name string, payload []byte, opts logstore.AppendOptions) (uint64, error) {
	if l == nil || l.n == nil {
		return 0, ErrClosed
	}
	at := opts.At
	if at.IsZero() {
		at = time.Now()
	}
	res, err := l.n.apply(opLogAppend, logAppendArg{
		Name:    name,
		Payload: payload,
		Kind:    opts.Kind,
		Key:     opts.Key,
		At:      at.UnixNano(),
	})
	if err != nil {
		return 0, err
	}
	seq, _ := res.(uint64)
	return seq, nil
}

// Trim replicates log.Log.Trim and returns how many entries it removed.
func (l *Log) Trim(name string, before uint64) (int, error) {
	if l == nil || l.n == nil {
		return 0, ErrClosed
	}
	res, err := l.n.apply(opLogTrim, logTrimArg{Name: name, Before: before})
	if err != nil {
		return 0, err
	}
	removed, _ := res.(int)
	return removed, nil
}

func (f *fsm) applyLogAppend(ctx context.Context, a logAppendArg) any {
	st := f.node.storeHandle()
	if st == nil || st.Logs() == nil {
		return ErrClosed
	}
	seq, err := st.Logs().Log(a.Name).Append(ctx, a.Payload, logstore.AppendOptions{
		Kind: a.Kind,
		Key:  a.Key,
		At:   time.Unix(0, a.At).UTC(),
	})
	if err != nil {
		return err
	}
	return seq
}

func (f *fsm) applyLogTrim(ctx context.Context, a logTrimArg) any {
	st := f.node.storeHandle()
	if st == nil || st.Logs() == nil {
		return ErrClosed
	}
	removed, err := st.Logs().Log(a.Name).Trim(ctx, a.Before)
	if err != nil {
		return err
	}
	return removed
}
