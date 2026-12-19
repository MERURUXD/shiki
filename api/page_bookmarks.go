package api

import "time"

// PageBookmark locates the original edition, including for missing chapters
// and uninstalled sources. Page is zero-based. CreatedAt is absent when
// the bookmark predates time tracking. Standalone manga have no work ID.
type PageBookmark struct {
	WorkID          int64      `json:"workId,omitempty"`
	MangaID         int64      `json:"mangaId"`
	Title           string     `json:"title"`
	ChapterID       int64      `json:"chapterId"`
	ChapterName     string     `json:"chapterName"`
	ChapterMissing  bool       `json:"chapterMissing"`
	SourceID        int64      `json:"sourceId"`
	SourceName      string     `json:"sourceName"`
	SourceAvailable bool       `json:"sourceAvailable"`
	Page            int        `json:"page"`
	CreatedAt       *time.Time `json:"createdAt,omitempty"`
}

type PageBookmarkPage struct {
	Entries []PageBookmark `json:"entries"`
	Next    string         `json:"next"`
}
