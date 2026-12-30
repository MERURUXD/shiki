package backup

import (
	"maps"
	"slices"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
	"github.com/MERURUXD/shiki/internal/tracking"
)

// trackers are the trackers whose backup entries become track records.
// Mihon and Shiki number them, their statuses and their scores alike.
// Entries of other trackers stay in the manga's residue.
var trackers = map[model.TrackerID]bool{model.TrackerMyAnimeList: true, model.TrackerAniList: true, model.TrackerBangumi: true}

// splitTracks takes the entries that can become track records out of a
// manga's unknown fields: one per supported tracker, bound to an entry.
func splitTracks(unknown []byte) ([]store.ImportTrack, []byte, error) {
	seen := map[int32]bool{}
	entries, rest, err := mihon.SplitTracking(unknown, func(t mihon.Tracking) bool {
		ok := trackers[model.TrackerID(t.SyncID)] && t.MediaID > 0 && !seen[t.SyncID]
		seen[t.SyncID] = seen[t.SyncID] || ok
		return ok
	})
	if err != nil {
		return nil, nil, err
	}
	out := make([]store.ImportTrack, len(entries))
	for i, e := range entries {
		out[i] = store.ImportTrack{Track: fromEntry(e), Backup: e.Raw}
	}
	return out, rest, nil
}

// Trackers lists the supported trackers the backup has entries for, which
// become track records once the user is logged in to them.
func Trackers(b *mihon.Backup) ([]model.TrackerID, error) {
	seen := map[model.TrackerID]bool{}
	for _, m := range b.Manga {
		tracks, _, err := splitTracks(m.Unknown)
		if err != nil {
			return nil, err
		}
		for _, t := range tracks {
			seen[t.Track.Tracker] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// joinTracks puts the user's track records back among a manga's unknown
// fields. A record replaces any residue entry of its tracker, which an
// import from before track records were kept left there.
func joinTracks(residue []byte, tracks []store.ExportTrack) ([]byte, error) {
	if len(tracks) == 0 {
		return residue, nil
	}
	has := map[int32]bool{}
	for _, t := range tracks {
		has[int32(t.Tracker)] = true
	}
	_, out, err := mihon.SplitTracking(residue, func(t mihon.Tracking) bool { return has[t.SyncID] })
	if err != nil {
		return nil, err
	}
	for _, t := range tracks {
		out = mihon.AppendTracking(out, toEntry(t))
	}
	return out, nil
}

func fromEntry(e mihon.Tracking) model.Track {
	return model.Track{
		Tracker:         model.TrackerID(e.SyncID),
		RemoteID:        e.MediaID,
		LibraryID:       e.LibraryID,
		Title:           e.Title,
		URL:             e.URL,
		Status:          int(e.Status),
		LastChapterRead: finite(e.LastChapterRead, 0),
		TotalChapters:   int(e.TotalChapters),
		Score:           finite(e.Score, 0),
		StartedAt:       dayOf(e.StartedAt),
		FinishedAt:      dayOf(e.FinishedAt),
		Private:         e.Private,
	}
}

// toEntry writes the record as Mihon would. While it still reads as the
// entry it was imported from, that entry goes back as it was, keeping the
// exact reading times a day cannot hold; otherwise the record is encoded
// with the entry's unknown fields.
func toEntry(t store.ExportTrack) mihon.Tracking {
	var unknown []byte
	if t.Backup != nil {
		if old, err := mihon.UnmarshalTracking(t.Backup); err == nil {
			if sameTrack(fromEntry(old), t.Track) {
				return mihon.Tracking{Raw: t.Backup}
			}
			unknown = old.Unknown
		}
	}
	return mihon.Tracking{
		SyncID:          int32(t.Tracker),
		LibraryID:       t.LibraryID,
		MediaID:         t.RemoteID,
		URL:             t.URL,
		Title:           t.Title,
		LastChapterRead: float32(t.LastChapterRead),
		TotalChapters:   int32(t.TotalChapters),
		Score:           float32(t.Score),
		Status:          int32(t.Status),
		StartedAt:       dayMillis(t.StartedAt),
		FinishedAt:      dayMillis(t.FinishedAt),
		Private:         t.Private,
		Unknown:         unknown,
	}
}

// sameTrack compares progress and score in the precision a backup holds, so
// records stored before imports restored decimals still match their entry.
func sameTrack(a, b model.Track) bool {
	return a.Tracker == b.Tracker && a.RemoteID == b.RemoteID && a.LibraryID == b.LibraryID &&
		a.Title == b.Title && a.URL == b.URL && a.Status == b.Status && float32(a.LastChapterRead) == float32(b.LastChapterRead) &&
		a.TotalChapters == b.TotalChapters && float32(a.Score) == float32(b.Score) && a.StartedAt.Equal(b.StartedAt) &&
		a.FinishedAt.Equal(b.FinishedAt) && a.Private == b.Private
}

// dayOf is the calendar day of a Mihon reading time, which Mihon takes at
// the device's midnight.
func dayOf(ms int64) time.Time {
	if ms <= 0 || ms >= maxMillis {
		return time.Time{}
	}
	return tracking.Day(time.UnixMilli(ms))
}

// dayMillis is the local midnight of a day, as Mihon stores it.
func dayMillis(day time.Time) int64 {
	if day.IsZero() {
		return 0
	}
	y, m, d := day.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local).UnixMilli()
}
