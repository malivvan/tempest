package vector

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"

	binco "github.com/malivvan/tempest/internal/binco"
)

// ErrCursorMismatch reports a cursor produced by a different filter.
var ErrCursorMismatch = errors.New("vector: cursor does not match the filter")

// ListCursor resumes ListPointsPage. Its fields are opaque to callers.
type ListCursor struct {
	AfterID string
	Shape   string
}

// ListPointsPage returns one stable page of points matching filter in
// ascending ID order. A cursor from a different filter is rejected with
// ErrCursorMismatch, and inserts or deletes between pages neither duplicate
// nor skip an ID.
func (c *Collection) ListPointsPage(filter *Filter, limit int, after *ListCursor) ([]PointStruct, *ListCursor, error) {
	shape, err := filterShape(filter)
	if err != nil {
		return nil, nil, err
	}
	if after != nil && after.Shape != shape {
		return nil, nil, ErrCursorMismatch
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, nil, ErrClosed
	}
	ids := c.sortedFilterIDs(filter)
	c.mu.RUnlock()

	want := limit
	if want > 0 {
		want++ // read one past the page to know whether a cursor is needed
	}
	out := make([]PointStruct, 0, want)
	for _, id := range ids {
		if after != nil && id <= after.AfterID {
			continue
		}
		point, err := c.index.Get(id)
		if err != nil {
			return nil, nil, err
		}
		if point == nil || pointExpired(point, c.now()) {
			continue
		}
		out = append(out, *point)
		if want > 0 && len(out) >= want {
			break
		}
	}
	var cursor *ListCursor
	if limit > 0 && len(out) > limit {
		out = out[:limit]
		cursor = &ListCursor{AfterID: out[limit-1].ID, Shape: shape}
	}
	if len(out) == 0 {
		return out, nil, nil
	}
	return out, cursor, nil
}

func filterShape(filter *Filter) (string, error) {
	if filter == nil {
		filter = &Filter{}
	}
	h := fnv.New64a()
	var field [8]byte
	writeAny := func(v any) error {
		dynamic, err := binco.From(v)
		if err != nil {
			return err
		}
		raw, err := binco.Encode(binco.AnyBinco, dynamic)
		if err != nil {
			return err
		}
		_, _ = h.Write(raw)
		return nil
	}
	writeCondition := func(c Condition) error {
		_, _ = h.Write([]byte(c.Key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(c.Type))
		_, _ = h.Write([]byte{0})
		if err := writeAny(c.Match.Value); err != nil {
			return err
		}
		if c.Range == nil {
			_, _ = h.Write([]byte{0})
			return nil
		}
		_, _ = h.Write([]byte{1})
		for _, v := range []any{c.Range.GT, c.Range.GTE, c.Range.LT, c.Range.LTE} {
			if err := writeAny(v); err != nil {
				return err
			}
		}
		return nil
	}
	for _, group := range [][]Condition{filter.Must, filter.MustNot} {
		binary.BigEndian.PutUint64(field[:], uint64(len(group)))
		_, _ = h.Write(field[:])
		for _, c := range group {
			if err := writeCondition(c); err != nil {
				return "", fmt.Errorf("vector: encode filter for cursor: %w", err)
			}
		}
	}
	return fmt.Sprintf("%x", h.Sum64()), nil
}
