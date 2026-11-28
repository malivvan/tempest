package vector

import (
	"context"
	"errors"
	"fmt"
	"github.com/malivvan/tempest/internal"
)

// Reserved payload keys that carry a point's ownership. They are owned by the
// store: a caller payload that uses them is rejected.
const (
	ScopeTenantPayloadKey     = "__tenant__"
	ScopeSubjectPayloadKey    = "__subject__"
	ScopeVisibilityPayloadKey = "__visibility__"
)

// ErrScopeRequired reports the use of a context-less entry point on a scoped
// collection. Scoping is enforced per call, so the caller must supply the
// scope: use the Context variants.
var ErrScopeRequired = errors.New("vector: collection is scoped; use the context-aware methods")

// payloadString reads a string payload value.
func payloadString(p Payload, key string) string {
	if p == nil {
		return ""
	}
	s, _ := p[key].(string)
	return s
}

// payloadScope reads the ownership recorded on a payload.
func payloadScope(p Payload) internal.Values {
	return internal.Values{
		Tenant:  payloadString(p, ScopeTenantPayloadKey),
		Subject: payloadString(p, ScopeSubjectPayloadKey),
		Visible: payloadString(p, ScopeVisibilityPayloadKey),
	}
}

// scopeCheck returns the calling scope, or ErrScopeRequired when a scoped
// collection is used through a context-less entry point.
func (c *Collection) scopeCheck(ctx context.Context) (internal.Scope, error) {
	if !c.scope {
		return internal.Scope{}, nil
	}
	if ctx == nil {
		return internal.Scope{}, ErrScopeRequired
	}
	return internal.Require(ctx)
}

// stampPoints fills the ownership payload of points about to be written. The
// caller's payload map is never mutated, and a point that already belongs to
// another scope is refused instead of being taken over.
func (c *Collection) stampPoints(sc internal.Scope, points []PointStruct) ([]PointStruct, error) {
	out := make([]PointStruct, len(points))
	for i, p := range points {
		stamped := make(Payload, len(p.Payload)+3)
		for k, v := range p.Payload {
			stamped[k] = v
		}
		values := sc.Values()
		if existing, err := c.index.Get(p.ID); err == nil && existing != nil {
			prev := payloadScope(existing.Payload)
			if !prev.Readable(sc) {
				return nil, fmt.Errorf("%w: point %q", internal.ErrDenied, p.ID)
			}
			// An existing point keeps its owner.
			values = prev
		}
		stamped[ScopeTenantPayloadKey] = values.Tenant
		stamped[ScopeSubjectPayloadKey] = values.Subject
		stamped[ScopeVisibilityPayloadKey] = values.Visible
		out[i] = p
		out[i].Payload = stamped
	}
	return out, nil
}

// keepScopedPoints drops the points the reading scope may not see.
func keepScopedPoints(points []PointStruct, sc internal.Scope) []PointStruct {
	out := points[:0]
	for i := range points {
		if payloadScope(points[i].Payload).Readable(sc) {
			out = append(out, points[i])
		}
	}
	return out
}

// keepScopedScored drops the hits the reading scope may not see.
func keepScopedScored(points []ScoredPoint, sc internal.Scope) []ScoredPoint {
	out := points[:0]
	for i := range points {
		if payloadScope(points[i].Payload).Readable(sc) {
			out = append(out, points[i])
		}
	}
	return out
}
