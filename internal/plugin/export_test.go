package plugin

// SetMaxManifestReply lowers the manifest size limit for a test.
func SetMaxManifestReply(n uint32) (restore func()) {
	old := maxManifestReply
	maxManifestReply = n
	return func() { maxManifestReply = old }
}
