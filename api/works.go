package api

// Work is an account's set of manga that the user wants to see together.
// MangaIDs contain the individual source entries and include PrimaryMangaID.
// Revision is required to change or delete an existing work.
type Work struct {
	ID             int64   `json:"workId,omitempty"`
	Revision       int64   `json:"revision,omitempty"`
	PrimaryMangaID int64   `json:"primaryMangaId"`
	MangaIDs       []int64 `json:"mangaIds"`
}

// SaveWork sets the complete membership and primary manga. Creation needs
// at least two manga and omits Revision. An existing work can keep one manga.
// A work can have up to 50 members.
type SaveWork struct {
	Revision       int64   `json:"revision,omitempty"`
	PrimaryMangaID int64   `json:"primaryMangaId"`
	MangaIDs       []int64 `json:"mangaIds"`
}

// WorkLibraryEntry represents one work or one unassociated library manga.
// The latter has no work id or revision. MangaSummary describes the primary
// manga, and Categories contains the categories of all favorited members.
type WorkLibraryEntry struct {
	Work
	LibraryEntry
}

type WorkLibrary struct {
	Categories []Category         `json:"categories"`
	Entries    []WorkLibraryEntry `json:"entries"`
}
