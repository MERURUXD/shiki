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

// WorkMarks is a coherent view of the caller's works and Sukimi metadata,
// including works with no members in the library.
type WorkMarks struct {
	Works  []WorkMarkGroup   `json:"works"`
	Values map[string]string `json:"values"`
	// SourceRatings includes unavailable sources, keyed by decimal source ID.
	// Before level 9 AdultSources also included mixed sources.
	SourceRatings map[string]string `json:"sourceRatings"`
	AdultSources  []int64           `json:"adultSources"`
}

type WorkMarkGroup struct {
	Work
	// SourceIDs follows MangaIDs in the same order.
	SourceIDs []int64 `json:"sourceIds"`
	// HiddenCoverMangaIDs lists source editions with a legacy manual hide.
	// Historical only. The explicit work setting takes precedence.
	HiddenCoverMangaIDs []int64           `json:"hiddenCoverMangaIds,omitempty"`
	Values              map[string]string `json:"values"`
}

// WorkMarkEdit changes one property only if the manga still resolves to the
// supplied work (zero means ungrouped) and the property still has Previous.
// Empty Value clears the property.
type WorkMarkEdit struct {
	MangaID      int64  `json:"mangaId"`
	WorkID       int64  `json:"workId,omitempty"`
	Feature      string `json:"feature"`
	Previous     string `json:"previous"`
	Value        string `json:"value"`
	RequireUnset bool   `json:"requireUnset,omitempty"`
}

type MergeWorks struct {
	Revision      int64 `json:"revision"`
	OtherID       int64 `json:"otherId"`
	OtherRevision int64 `json:"otherRevision"`
}

// WorkLibraryTarget identifies one card by any member and its observed
// grouping. Leave WorkID and Revision zero only for an ungrouped manga.
type WorkLibraryTarget struct {
	MangaID  int64 `json:"mangaId"`
	WorkID   int64 `json:"workId,omitempty"`
	Revision int64 `json:"revision,omitempty"`
}

// WorkLibraryEdit changes all targets atomically (API level 11).
// "add" favorites the primary only if no member is in the library and
// optionally adds Categories. "remove" drops all favorites in the work.
// "set" replaces categories on favorited members. "change" adds Categories
// and subtracts Remove on favorited members. An effective work edit advances
// its revision. Refresh the work before submitting a different edit.
type WorkLibraryEdit struct {
	Targets    []WorkLibraryTarget `json:"targets"`
	Action     string              `json:"action"`
	Categories []int64             `json:"categories,omitempty"`
	Remove     []int64             `json:"remove,omitempty"`
}
