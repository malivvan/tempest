package vector

import "math"

// Sparse vectors are stored as (dimension index, weight) maps for embeddings whose
// dimensions are not all meaningful — a term-weighted or token-weighted vector has
// a handful of non-zero entries among millions of possible ones, and storing it
// densely would cost the whole dimension to say "zero" for most of it.
//
// These helpers score them directly: the dot product walks the smaller map, and
// the other metrics treat a missing index as a zero weight, so a sparse query and a
// sparse document of different vocabularies still compare correctly.

// sparseDotProduct returns the sum of the products of the shared indices.
func sparseDotProduct(a, b map[uint32]float32) float32 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	// Walk the smaller map so the loop runs over the shorter side.
	small, large := a, b
	if len(b) < len(a) {
		small, large = b, a
	}
	var sum float32
	for idx, value := range small {
		if other, ok := large[idx]; ok {
			sum += value * other
		}
	}
	return sum
}

// sparseNorm returns the Euclidean length of a sparse vector.
func sparseNorm(v map[uint32]float32) float32 {
	var sum float32
	for _, value := range v {
		sum += value * value
	}
	return float32(math.Sqrt(float64(sum)))
}

// sparseDistance returns the distance between two sparse vectors under the
// collection metric: the dot product for Dot, the cosine similarity for Cosine,
// and the Euclidean distance for Euclid. A missing index is a zero weight.
func sparseDistance(metric Distance, a, b map[uint32]float32) float32 {
	switch metric {
	case Euclid:
		var sum float32
		for idx, av := range a {
			delta := av - b[idx]
			sum += delta * delta
		}
		for idx, bv := range b {
			if _, ok := a[idx]; ok {
				continue
			}
			sum += bv * bv
		}
		return float32(math.Sqrt(float64(sum)))
	case Dot:
		return sparseDotProduct(a, b)
	case Cosine:
		fallthrough
	default:
		normA, normB := sparseNorm(a), sparseNorm(b)
		if normA == 0 || normB == 0 {
			return 0
		}
		return sparseDotProduct(a, b) / (normA * normB)
	}
}

// scoreVector returns the distance between one query vector and one stored vector
// under the metric, scoring each part both of them have. matched is false when they
// share no part, which is what makes a point a non-hit rather than a zero score.
//
// A vector holds either a dense or a sparse part: a name that carries both is
// rejected at write time, so no scoring path has to decide which one wins.
func scoreVector(metric Distance, query, stored Vector) (score float32, matched bool) {
	if len(query.Dense) > 0 && len(query.Dense) == len(stored.Dense) {
		score += CalculateDistance(metric, query.Dense, stored.Dense)
		matched = true
	}
	if len(query.Sparse) > 0 && len(stored.Sparse) > 0 {
		score += sparseDistance(metric, query.Sparse, stored.Sparse)
		matched = true
	}
	return score, matched
}
