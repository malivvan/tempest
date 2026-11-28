// The root bucket names of tempest's stores.
//
// The values are the persisted top-level bucket names: append a name for a new
// store and never rename an existing one, because on-disk data and external
// tools depend on the exact strings. They live under internal/ so the registry
// is not part of the public API; the names themselves are documented in
// README.md and AGENTS.md for tools that read a database directly.
package internal

const (
	SYSTEM string = "system" // SYSTEM identifies the store header and key derivation.
	LEDGER string = "ledger" // LEDGER identifies the tamper-evident trace log.
	SEARCH string = "search" // SEARCH identifies the full-text store.
	RECORD string = "record" // RECORD identifies the record store.
	SERIES string = "series" // SERIES identifies the time-series store.
	VECTOR string = "vector" // VECTOR identifies the vector store.
	GRAPHS string = "graphs" // GRAPHS identifies the property-graph store.
	FSTREE string = "fstree" // FSTREE identifies the file-system store.
	OBJECT string = "object" // OBJECT identifies the flat object store.
	EVENTS string = "events" // EVENTS identifies the append-only event-stream store.
	QUEUES string = "queues" // QUEUES identifies the durable job and lease registry.

	// PARTITIONS is the bucket that holds one key domain per partition, each
	// created by Store.Partition: PARTITIONS/<id>/<store> mirrors the
	// conventional roots under a partition's own keys. The registry that holds
	// those keys lives in the system bucket instead.
	PARTITIONS string = "partitions"
)
