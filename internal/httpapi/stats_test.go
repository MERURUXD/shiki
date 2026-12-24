package httpapi

import (
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestStatsNullableDateBucketsHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	session := e.setupAdmin()
	tok := session.AccessToken
	_, chapters := e.seedManga("boundary-stats", 2)

	maxAt := time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC)
	// Requests no longer store a time this far ahead, but older data has one.
	if err := e.db.PatchChapterStates(t.Context(), model.UserID(session.User.ID), []model.ChapterID{model.ChapterID(chapters[0])},
		store.StatePatch{Read: ptr(true), ReadAt: maxAt}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		path     string
		wantDays int
	}{
		{"utc0 manga", "/api/v1/stats?top=5", 1},
		{"utc+8 manga", "/api/v1/stats?top=5&utcOffset=480", 0},
		{"utc+8 work", "/api/v1/stats?top=5&utcOffset=480&groupBy=work", 0},
		{"utc-8 manga", "/api/v1/stats?top=5&utcOffset=-480", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got api.Stats
			e.want(200, "GET", tc.path, tok, nil, &got)
			if got.ChaptersRead != 1 {
				t.Fatalf("%s chaptersRead = %d, want 1", tc.name, got.ChaptersRead)
			}
			if len(got.Days) != tc.wantDays {
				t.Fatalf("%s days = %+v, want %d", tc.name, got.Days, tc.wantDays)
			}
			for _, d := range got.Days {
				if d.Date == "" {
					t.Fatalf("%s returned empty day bucket: %+v", tc.name, got.Days)
				}
			}
		})
	}
}
