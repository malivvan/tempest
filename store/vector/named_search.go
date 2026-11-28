package vector

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// contentHashKey is the reserved payload key UpsertIfChanged records the content
// hash under. It is store-managed like the expiry key, so it survives a reopen and
// a later call with the same hash can skip the write.
const contentHashKey = "__content_hash__"

// isDefaultVector reports whether a vector name means the point's default
// embedding.
func isDefaultVector(name string) bool {
	return name == "" || name == defaultVectorName
}

// SearchVector scores the collection by one dense named vector and returns the
// closest topK points. The default vector ("" or "default") is answered by the
// in-memory index; any other name scans the stored points.
func (c *Collection) SearchVector(name string, query []float32, filter *Filter, topK int) ([]ScoredPoint, error) {
	return c.SearchVectorQuery(name, Vector{Dense: query}, filter, topK)
}

// SearchVectors scores every candidate as the weighted sum of its per-name dense
// similarity, which is what a multi-vector collection needs (a title vector and a
// body vector, weighted differently).
func (c *Collection) SearchVectors(queries map[string][]float32, weights map[string]float32, filter *Filter, topK int) ([]ScoredPoint, error) {
	vectors := make(map[string]Vector, len(queries))
	for name, query := range queries {
		vectors[name] = Vector{Dense: query}
	}
	return c.SearchVectorQueries(vectors, weights, filter, topK)
}

// SearchVectorQuery scores the collection by one named vector, dense or sparse.
// A sparse query matches the named vector's sparse part; a dense query matches its
// dense part.
func (c *Collection) SearchVectorQuery(name string, query Vector, filter *Filter, topK int) ([]ScoredPoint, error) {
	return c.SearchVectorQueries(map[string]Vector{name: query}, nil, filter, topK)
}

// SearchVectorQueries scores every candidate as the weighted sum of its per-name
// similarity. A negative weight is rejected and a missing weight counts as 1.
//
// A vector holds one part: a dense embedding or a sparse (dimension, weight) map.
// A query that carries both is rejected, and so is a stored named vector that does
// — one name is either dense or sparse, never both.
//
// Ordering follows the collection metric: descending for Cosine and Dot,
// ascending for Euclid (whose score is a distance). A point that has none of the
// queried vectors, or whose vector shares no part with the query, is not a hit.
// The scan is exact and costs one pass over the points the filter matches; only a
// single dense query of the default vector uses the in-memory index.
func (c *Collection) SearchVectorQueries(queries map[string]Vector, weights map[string]float32, filter *Filter, topK int) ([]ScoredPoint, error) {
	if c == nil {
		return nil, ErrInvalidConfig
	}
	if c.scope {
		return nil, ErrScopeRequired
	}
	if len(queries) == 0 {
		return nil, fmt.Errorf("%w: no query vector", ErrInvalidConfig)
	}
	if topK <= 0 {
		return nil, fmt.Errorf("topK must be greater than 0, got %d", topK)
	}
	for name, w := range weights {
		if w < 0 {
			return nil, fmt.Errorf("%w: negative weight for vector %q", ErrInvalidConfig, name)
		}
	}
	for name, query := range queries {
		switch {
		case len(query.Dense) == 0 && len(query.Sparse) == 0:
			return nil, fmt.Errorf("%w: query vector %q is empty", ErrInvalidConfig, name)
		case len(query.Dense) > 0 && len(query.Sparse) > 0:
			return nil, fmt.Errorf("%w: query vector %q is both dense and sparse", ErrInvalidConfig, name)
		}
	}

	// A single default-vector query with a unit weight is the indexed path.
	if len(queries) == 1 {
		for name, q := range queries {
			w, ok := weights[name]
			if !ok {
				w = 1
			}
			if isDefaultVector(name) && w == 1 && len(q.Dense) > 0 {
				return c.search(q.Dense, filter, topK)
			}
		}
	}

	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return nil, ErrClosed
	}
	if c.mixed && !c.allowMixed {
		c.mu.RUnlock()
		return nil, ErrMixedModels
	}
	// The in-memory index already applies the payload filter.
	points := c.index.GetPointsByFilter(filter)
	metric := c.Metric
	c.mu.RUnlock()

	now := c.now()
	scored := make([]ScoredPoint, 0, len(points))
	for i := range points {
		p := &points[i]
		if p == nil {
			continue
		}
		var (
			score   float32
			matched int
		)
		for name, query := range queries {
			vector, ok := namedVectorOf(p, name)
			if !ok {
				continue
			}
			part, ok := scoreVector(metric, query, vector)
			if !ok {
				continue
			}
			w, ok := weights[name]
			if !ok {
				w = 1
			}
			score += w * part
			matched++
		}
		if matched == 0 || expiredPayload(p.Payload, now) {
			continue
		}
		scored = append(scored, ScoredPoint{
			ID:      p.ID,
			Version: p.Version,
			Score:   score,
			Payload: clonePayload(p.Payload),
		})
	}

	ascending := metric == Euclid
	sort.Slice(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			if ascending {
				return scored[i].Score < scored[j].Score
			}
			return scored[i].Score > scored[j].Score
		}
		return scored[i].ID < scored[j].ID
	})
	if len(scored) > topK {
		scored = scored[:topK]
	}
	return scored, nil
}

// namedVectorOf returns the named vector of a point, treating the default name as
// the point's own vector.
func namedVectorOf(p *PointStruct, name string) (Vector, bool) {
	if isDefaultVector(name) {
		if len(p.Vector) == 0 {
			return Vector{}, false
		}
		return Vector{Dense: p.Vector}, true
	}
	v, ok := p.Vectors[name]
	return v, ok
}

// UpdatePayload merges patch into the payload of one point, leaving its vectors
// untouched. A nil value in the patch removes that key. The point must exist; the
// write goes through the normal buffered path, so the change is durable after
// Flush, the flush threshold, or Close.
func (c *Collection) UpdatePayload(id string, patch Payload) error {
	if c == nil {
		return ErrInvalidConfig
	}
	if c.scope {
		return ErrScopeRequired
	}
	return c.updatePayload(id, patch)
}

// UpdatePayloadContext is UpdatePayload for a scoped collection: it returns only
// for a point the calling scope may write.
func (c *Collection) UpdatePayloadContext(ctx context.Context, id string, patch Payload) error {
	if _, err := c.scopeCheck(ctx); err != nil {
		return err
	}
	return c.updatePayload(id, patch)
}

func (c *Collection) updatePayload(id string, patch Payload) error {
	if id == "" {
		return fmt.Errorf("%w: point id is required", ErrInvalidConfig)
	}
	if len(patch) == 0 {
		return nil
	}
	if err := validatePayloadKeys([]PointStruct{{ID: id, Payload: patch}}); err != nil {
		return err
	}

	point, err := c.Get(id)
	if err != nil {
		return err
	}
	if point == nil {
		return fmt.Errorf("%w: %s", ErrPointNotFound, id)
	}
	if point.Payload == nil && len(patch) > 0 {
		point.Payload = make(Payload, len(patch))
	}
	for k, v := range patch {
		if v == nil {
			delete(point.Payload, k)
			continue
		}
		point.Payload[k] = v
	}
	// The vector is unchanged, so the stored vector bytes are unchanged: the codec
	// is deterministic and only the payload section differs.
	return c.upsert([]PointStruct{*point})
}

// UpsertIfChanged stores p under id unless the stored content hash already equals
// contentHash, and reports whether it wrote. It is the idempotent ingestion path
// for a source that can hand out a hash of the document it is pushing: a re-sync
// that changed nothing costs one in-memory lookup and no write.
func (c *Collection) UpsertIfChanged(id, contentHash string, p PointStruct) (bool, error) {
	if c == nil {
		return false, ErrInvalidConfig
	}
	if c.scope {
		return false, ErrScopeRequired
	}
	if id == "" {
		return false, fmt.Errorf("%w: point id is required", ErrInvalidConfig)
	}
	if contentHash != "" {
		current, err := c.Get(id)
		if err != nil && !errors.Is(err, ErrPointNotFound) {
			return false, err
		}
		if current != nil && payloadString(current.Payload, contentHashKey) == contentHash {
			return false, nil
		}
	}

	p.ID = id
	if p.Payload == nil {
		p.Payload = make(Payload, 1)
	}
	if contentHash != "" {
		p.Payload[contentHashKey] = contentHash
	}
	if err := c.upsert([]PointStruct{p}); err != nil {
		return false, err
	}
	return true, nil
}
