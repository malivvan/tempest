package cluster

import (
	"context"
	"time"

	eventstore "github.com/malivvan/tempest/store/events"
)

// Events is the replicated write view of the append-only event-stream sub-store.
type Events struct{ n *Node }

// eventAppendArg carries everything that decides the stored frame, including the
// timestamp: the sequence is fixed by the replicated order, and the timestamp
// has to be fixed by the command so every replica writes byte-identical frames.
type eventAppendArg struct {
	Name    string `json:"name"`
	Payload []byte `json:"payload,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Key     string `json:"key,omitempty"`
	At      int64  `json:"at,omitempty"`
}

// eventTrimArg carries a trim watermark.
type eventTrimArg struct {
	Name   string `json:"name"`
	Before uint64 `json:"before"`
}

// Events returns the replicated event-stream sub-store.
func (n *Node) Events() *Events {
	if n == nil {
		return nil
	}
	return &Events{n: n}
}

// Append replicates events.Stream.Append and returns the sequence number the leader
// assigned. The timestamp is chosen once, on the leader, and travels in the
// command so every replica stores the same frame.
func (l *Events) Append(name string, payload []byte, opts eventstore.AppendOptions) (uint64, error) {
	if l == nil || l.n == nil {
		return 0, ErrClosed
	}
	at := opts.At
	if at.IsZero() {
		at = time.Now()
	}
	res, err := l.n.apply(opEventAppend, eventAppendArg{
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

// Trim replicates events.Stream.Trim and returns how many entries it removed.
func (l *Events) Trim(name string, before uint64) (int, error) {
	if l == nil || l.n == nil {
		return 0, ErrClosed
	}
	res, err := l.n.apply(opEventTrim, eventTrimArg{Name: name, Before: before})
	if err != nil {
		return 0, err
	}
	removed, _ := res.(int)
	return removed, nil
}

func (f *fsm) applyEventAppend(ctx context.Context, a eventAppendArg) any {
	st := f.node.storeHandle()
	if st == nil || st.Events(nil) == nil {
		return ErrClosed
	}
	seq, err := st.Events(nil).Stream(a.Name).Append(ctx, a.Payload, eventstore.AppendOptions{
		Kind: a.Kind,
		Key:  a.Key,
		At:   time.Unix(0, a.At).UTC(),
	})
	if err != nil {
		return err
	}
	return seq
}

func (f *fsm) applyEventTrim(ctx context.Context, a eventTrimArg) any {
	st := f.node.storeHandle()
	if st == nil || st.Events(nil) == nil {
		return ErrClosed
	}
	removed, err := st.Events(nil).Stream(a.Name).Trim(ctx, a.Before)
	if err != nil {
		return err
	}
	return removed
}
