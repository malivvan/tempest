package search

// sivInfo domain-separates the deterministic token cipher. It binds the schema
// so two schemas never derive the same ciphertext for the same term.
func sivInfo(schema string) string {
	if schema == "" {
		schema = "default"
	}
	return "tempest/search/siv/" + schema + "/v1"
}
