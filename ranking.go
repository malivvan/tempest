// Ranking combines ranked result lists.
//
// It is intentionally small: ranking policy, weights and which lists to trust
// stay in the caller. The helpers here are reciprocal rank fusion, which merges
// lists by rank without comparing incomparable scores, and weighted fusion,
// which normalizes each list before combining it with a weight.
package tempest

import "sort"

// Result is one candidate in a ranked list.
type Result struct {
	// ID identifies the candidate; the same ID may appear in several lists.
	ID string
	// Score is the score reported by the producing search. RRF ignores it:
	// fusion is by rank, because a BM25 score and a cosine similarity cannot be
	// added meaningfully.
	Score float64
}

// DefaultRRFK is the constant used by RRF when k is non-positive. The usual
// literature value is 60.
const DefaultRRFK = 60

// RRF fuses ranked lists with reciprocal rank fusion: a candidate at 1-based
// rank r in a list contributes 1/(k+r), and contributions are summed across
// lists. A higher fused Score is better. The result is ordered by fused score
// descending and then by ID, so the output is deterministic.
//
// k damps the influence of top ranks; a non-positive k uses DefaultRRFK. Lists
// may be empty; the returned slice is empty when every list is empty.
func RRF(k int, lists ...[]Result) []Result {
	if k <= 0 {
		k = DefaultRRFK
	}
	scores := make(map[string]float64)
	for _, list := range lists {
		seen := make(map[string]struct{}, len(list))
		for i, item := range list {
			if item.ID == "" {
				continue
			}
			if _, ok := seen[item.ID]; ok {
				// A duplicated ID inside one list must not contribute twice.
				continue
			}
			seen[item.ID] = struct{}{}
			scores[item.ID] += 1 / float64(k+i+1)
		}
	}

	out := make([]Result, 0, len(scores))
	for id, score := range scores {
		out = append(out, Result{ID: id, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Fusion selects how several ranked lists are combined.
type Fusion int

const (
	// FusionRRF is reciprocal rank fusion, the default. It uses rank only and
	// is the safe choice when the underlying scores are incomparable.
	FusionRRF Fusion = iota
	// FusionWeighted normalizes each list to [0,1] and sums the weighted
	// scores. Use it when the caller knows the scales are comparable enough
	// for normalization, or when one arm should dominate.
	FusionWeighted
)

// String names the fusion mode.
func (f Fusion) String() string {
	if f == FusionWeighted {
		return "weighted"
	}
	return "rrf"
}

// Fuse combines lists with the requested fusion mode. A zero Fusion selects
// RRF, so callers that only care about the default can leave the field alone.
//
// weights applies to FusionWeighted only; a missing weight is one. k applies
// to FusionRRF only; a non-positive k uses DefaultRRFK.
func Fuse(f Fusion, k int, weights []float64, lists ...[]Result) []Result {
	if f == FusionWeighted {
		return Weighted(weights, lists...)
	}
	return RRF(k, lists...)
}

// Weighted normalizes each list to [0,1] independently, multiplies by the
// corresponding weight (missing weights are 1) and sums the contributions.
// Ties are ordered by ID, so the result is deterministic.
func Weighted(weights []float64, lists ...[]Result) []Result {
	scores := make(map[string]float64)
	for i, list := range lists {
		weight := 1.0
		if i < len(weights) {
			weight = weights[i]
		}
		for id, score := range normalize(list) {
			scores[id] += weight * score
		}
	}

	out := make([]Result, 0, len(scores))
	for id, score := range scores {
		out = append(out, Result{ID: id, Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// normalize maps a list's scores to [0,1]. When every score is equal, every
// candidate gets 1, so the list still contributes its weight. Duplicate IDs
// inside one list contribute once, matching RRF.
func normalize(list []Result) map[string]float64 {
	if len(list) == 0 {
		return nil
	}
	min, max := list[0].Score, list[0].Score
	for _, item := range list {
		if item.Score < min {
			min = item.Score
		}
		if item.Score > max {
			max = item.Score
		}
	}
	out := make(map[string]float64, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		if item.ID == "" {
			continue
		}
		if _, ok := seen[item.ID]; ok {
			continue
		}
		seen[item.ID] = struct{}{}
		if max == min {
			out[item.ID] = 1
			continue
		}
		out[item.ID] = (item.Score - min) / (max - min)
	}
	return out
}
