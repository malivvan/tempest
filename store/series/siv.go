package series

// sivInfo domain-separates the deterministic series-name cipher. It binds the
// schema so two schemas never derive the same ciphertext for the same name. The
// cipher itself lives in internal/crypto (SIVNameCipher).
func sivInfo(schema string) string {
	if schema == "" {
		schema = "default"
	}
	return "tempest/series/siv/" + schema + "/v1"
}
