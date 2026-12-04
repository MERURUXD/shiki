package sources

// SetAfterCacheMiss sets a function that runs between a reader's page
// cache lookup and its fetch. Set it before the manager reads pages.
func SetAfterCacheMiss(m *Manager, f func()) { m.afterCacheMiss = f }
