package vector

import "github.com/malivvan/tempest/store/vector/hnsw"

// Persisted names for the distance functions this package builds an HNSW graph
// with. They are part of the index-snapshot format: a snapshot records the name
// of the function it was built with and hnsw resolves it again on import, so the
// names must stay stable for as long as IndexFormatVersion accepts the snapshot.
const (
	distanceNameCosine = "tempest/cosine"
	distanceNameDot    = "tempest/dot"
	distanceNameEuclid = "tempest/euclid"
)

func init() {
	// hnsw only exports a graph whose distance function is registered by name,
	// which is what makes a persisted index readable again.
	hnsw.RegisterDistanceFunc(distanceNameCosine, cosineDistance)
	hnsw.RegisterDistanceFunc(distanceNameDot, dotDistance)
	hnsw.RegisterDistanceFunc(distanceNameEuclid, euclideanDistanceSquared)
}

// cosineDistance is the cosine distance between unit-length vectors, which is
// what the index stores after normalization: a single dot product.
func cosineDistance(a, b []float32) float32 {
	return 1 - dotProduct(a, b)
}

// dotDistance inverts the dot product because hnsw minimizes distance.
func dotDistance(a, b []float32) float32 {
	return -dotProduct(a, b)
}

// distanceFuncFor returns the distance function an HNSW graph ranks with for the
// given metric. Euclid ranks by squared distance, so only the final top-K scores
// take the square root.
func distanceFuncFor(metric Distance) hnsw.DistanceFunc {
	switch metric {
	case Euclid:
		return euclideanDistanceSquared
	case Dot:
		return dotDistance
	case Cosine:
		fallthrough
	default:
		return cosineDistance
	}
}
