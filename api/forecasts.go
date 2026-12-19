package api

import "time"

// UpdateForecast groups release history and per-edition estimates by current
// membership. Standalone manga have no WorkID. History is oldest first.
type UpdateForecast struct {
	WorkID         int64              `json:"workId,omitempty"`
	PrimaryMangaID int64              `json:"primaryMangaId"`
	History        []ChapterRelease   `json:"history"`
	Predictions    []UpdatePrediction `json:"predictions"`
}
type ChapterRelease struct {
	MangaID   int64     `json:"mangaId"`
	SourceID  int64     `json:"sourceId"`
	ChapterID int64     `json:"chapterId"`
	At        time.Time `json:"at"`
}

// Start and End bound the expected release. Reason explains an absent
// window. NextCheck is a separate estimate of this account's next eligible
// scheduled refresh. It is absent when scheduling is disabled or skipped.
type UpdatePrediction struct {
	MangaID   int64      `json:"mangaId"`
	SourceID  int64      `json:"sourceId"`
	Start     *time.Time `json:"start,omitempty"`
	End       *time.Time `json:"end,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	Samples   int        `json:"samples"`
	NextCheck *time.Time `json:"nextCheck,omitempty"`
}
