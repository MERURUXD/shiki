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

// SaveShelf sets the shelf definition. Omit Revision on creation.
// Match is "all" or "any". Position sorts ascending with ID as tiebreaker.
type SaveShelf struct {
	// Omit Icon on PUT to keep it. An empty string clears it.
	Icon     *string     `json:"icon,omitempty"`
	Revision int64       `json:"revision,omitempty"`
	Name     string      `json:"name"`
	Position int         `json:"position"`
	Match    string      `json:"match"`
	Rules    []ShelfRule `json:"rules"`
	// Omit Policy on PUT to keep it. A supplied map replaces it, with
	// missing keys set to false. Send explicit false values to clear
	// settings since an empty Go map is omitted.
	// Responses always include updateNotification, showOnHome,
	// showContinueReading, showUnreadCount, blurCovers, hideFromHome,
	// quickButton and pinFirst. The quick button adds a manual include
	// override. Pinned members sort first in the library.
	// Clients apply blurCovers and hideFromHome over other shelves' display
	// settings. Unknown keys, allowOutsideLibrary and removeAfterRead return 400.
	Policy map[string]bool `json:"policy,omitempty"`
}

type Shelf struct {
	SaveShelf
	ID int64 `json:"id"`
	// System identifies a built-in shelf ("nsfw"). Only its name, icon, position and policy are editable.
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
	Matched []int64 `json:"matched"`
	Unknown []int64 `json:"unknown"`
	// Subset of Unknown where a download rule is undecided while the
	// server volume is unavailable. Older servers omit this field.
	UnverifiedDownloads []int64 `json:"unverifiedDownloads"`
	Included            []int64 `json:"included,omitempty"`
	Excluded            []int64 `json:"excluded,omitempty"`
}

// EvaluateShelves adds complete copies on this device to server downloads
// for one evaluation. Supply up to MaxBatch chapter IDs from this instance
// and account. They are neither saved nor used for automatic downloads.
type EvaluateShelves struct {
	DeviceChapterIDs []int64 `json:"deviceChapterIds,omitempty"`
}

// PreviewShelf evaluates draft rules without saving them. Match and Rules
// have the same constraints as in SaveShelf. DeviceChapterIDs has the same
// scope as in EvaluateShelves.
type PreviewShelf struct {
	ID               int64       `json:"id,omitempty"` // Apply this shelf's overrides. Omit for a new shelf.
	Match            string      `json:"match"`
	Rules            []ShelfRule `json:"rules"`
	DeviceChapterIDs []int64     `json:"deviceChapterIds,omitempty"`
}

// ShelfPreview lists primary manga IDs as in ShelfResult. A missing category
// or preset leaves every card without an override unknown.
type ShelfPreview struct {
	Matched             []int64            `json:"matched"`
	Unknown             []int64            `json:"unknown"`
	UnverifiedDownloads []int64            `json:"unverifiedDownloads"` // Same meaning as in ShelfResult.
	Included            []int64            `json:"included,omitempty"`
	Excluded            []int64            `json:"excluded,omitempty"`
	Rules               []ShelfRulePreview `json:"rules"` // Same order as the request.
}

// ShelfRulePreview counts cards for one rule and for the remaining rules.
type ShelfRulePreview struct {
	Matched int  `json:"matched"`           // Cards meeting this rule alone, ignoring overrides.
	Unknown int  `json:"unknown"`           // Cards for which this rule alone is undecided.
	Without *int `json:"without,omitempty"` // Matches with overrides if removed. Omitted for a sole rule.
	Missing bool `json:"missing,omitempty"` // The category or preset does not exist for this account.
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
