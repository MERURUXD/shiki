package api

// ShelfRule supports is/isNot for flags (started, favorite, later, nsfw),
// positive IDs (category, source) and text (author, genre, tag).
// Counts (unread, downloaded, downloadedUnread), elapsed 24-hour periods
// (lastReadDays, updatedDays) and client-only estimatedMinutes use
// eq/gte/lte with Number. Unknown observations never equal zero.
type ShelfRule struct {
	Field  string `json:"field"`
	Op     string `json:"op"`
	Number int64  `json:"number"`
	Text   string `json:"text,omitempty"`
}

// SaveShelf replaces the complete definition. Omit Revision on creation.
// Match is "all" or "any". Position sorts ascending with ID as tiebreaker.
type SaveShelf struct {
	Revision int64       `json:"revision,omitempty"`
	Name     string      `json:"name"`
	Position int         `json:"position"`
	Match    string      `json:"match"`
	Rules    []ShelfRule `json:"rules"`
}

type Shelf struct {
	SaveShelf
	ID int64 `json:"id"`
	// System identifies a built-in shelf ("nsfw"). Only its name and position are editable.
	System string `json:"system,omitempty"`
	// Nonempty disables automatic downloads for the entire shelf.
	BackgroundBlock string `json:"backgroundBlock,omitempty"`
}

// ShelfResult uses the primary manga ID from each LibraryWorks card.
// Refresh after membership changes. Unknown entries are not confirmed matches.
// Included and Excluded are the cards a ShelfOverrides edit put on or kept
// off the shelf, whatever its rules say; Included cards are also in Matched.
type ShelfResult struct {
	Shelf
	Matched  []int64 `json:"matched"`
	Unknown  []int64 `json:"unknown"`
	Included []int64 `json:"included,omitempty"`
	Excluded []int64 `json:"excluded,omitempty"`
}

// ShelfOverrides is PUT /shelves/{id}/overrides. Mode is "include",
// "exclude" or "clear", which returns the manga to the rules. It applies to
// every member of the manga's works, like a category edit, and needs no
// shelf revision. Overrides of manga outside the library wait until they
// return to it. On the NSFW system shelf edits set or clear the NSFW mark.
type ShelfOverrides struct {
	MangaIDs []int64 `json:"mangaIds"`
	Mode     string  `json:"mode"`
}
