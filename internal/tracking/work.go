package tracking

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/MERURUXD/shiki/internal/model"
)

// WorkRecord is a work's binding to one entry on a tracker, held by the
// members in MangaIDs. Its record is the primary member's when that has
// one. Two WorkRecords on one tracker are a conflict: work writes on that
// tracker wait until the user unbinds one.
type WorkRecord struct {
	Record
	MangaIDs []model.MangaID
}

// writeKey is the turn a user's work writes on one tracker take, from
// reading the bindings to saving the result. Per entry would not do: a
// patch sends the whole record, so one that read before a concurrent push
// would send the old progress back, and two binds of one work to different
// entries would both pass the conflict check and both reach the tracker.
// The writes are the user's own and few, so one at a time costs nothing.
type writeKey struct {
	user    model.UserID
	tracker model.TrackerID
}

// WorkRecords returns the work's bindings, by tracker and entry.
func (s *Service) WorkRecords(ctx context.Context, uid model.UserID, id model.WorkID) ([]WorkRecord, error) {
	work, tracks, err := s.db.WorkTracks(ctx, uid, id)
	if err != nil {
		return nil, err
	}
	logins, err := s.db.TrackerLogins(ctx, uid)
	if err != nil {
		return nil, err
	}
	out := []WorkRecord{}
	for _, tr := range tracks {
		if n := len(out); n > 0 && out[n-1].Tracker == tr.Tracker && out[n-1].RemoteID == tr.RemoteID {
			out[n-1].MangaIDs = append(out[n-1].MangaIDs, tr.MangaID)
			if tr.MangaID == work.PrimaryMangaID {
				out[n-1].Record = s.record(tr, logins)
			}
			continue
		}
		out = append(out, WorkRecord{Record: s.record(tr, logins), MangaIDs: []model.MangaID{tr.MangaID}})
	}
	return out, nil
}

// workBinding returns the work's record of remote on the tracker, or
// ErrConflict if members are bound to other entries on it as well.
func (s *Service) workBinding(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64) (model.Track, Tracker, error) {
	t, err := s.tracker(tracker)
	if err != nil {
		return model.Track{}, nil, fmt.Errorf("%w: tracker %d is not supported", model.ErrUnavailable, tracker)
	}
	recs, err := s.WorkRecords(ctx, uid, id)
	if err != nil {
		return model.Track{}, nil, err
	}
	var bound *model.Track
	others := false
	for i, r := range recs {
		switch {
		case r.Tracker != tracker:
		case r.RemoteID == remote:
			bound = &recs[i].Track
		default:
			others = true
		}
	}
	switch {
	case bound == nil:
		return model.Track{}, nil, fmt.Errorf("%w: the work is not bound to entry %d on %s", model.ErrNotFound, remote, t.Info().Name)
	case others:
		return model.Track{}, nil, fmt.Errorf("%w: the work is bound to several entries on %s", model.ErrConflict, t.Info().Name)
	}
	return *bound, t, nil
}

// savedWork stores tr as the binding of every member of the work.
func (s *Service) savedWork(ctx context.Context, uid model.UserID, id model.WorkID, tr model.Track) (WorkRecord, error) {
	if _, err := s.db.SaveWorkTrack(ctx, uid, id, tr); err != nil {
		return WorkRecord{}, err
	}
	recs, err := s.WorkRecords(ctx, uid, id)
	if err != nil {
		return WorkRecord{}, err
	}
	for _, r := range recs {
		if r.Tracker == tr.Tracker && r.RemoteID == tr.RemoteID {
			return r, nil
		}
	}
	return WorkRecord{}, fmt.Errorf("%w: the work's binding is gone", model.ErrNotFound)
}

// savedWorkMember stores tr as the binding of every member of the work and
// returns the record of manga.
func (s *Service) savedWorkMember(ctx context.Context, uid model.UserID, id model.WorkID, manga model.MangaID, tr model.Track) (Record, error) {
	if _, err := s.db.SaveWorkTrack(ctx, uid, id, tr); err != nil {
		return Record{}, err
	}
	recs, err := s.Records(ctx, uid, manga)
	if err != nil {
		return Record{}, err
	}
	for _, r := range recs {
		if r.Tracker == tr.Tracker && r.RemoteID == tr.RemoteID {
			return r, nil
		}
	}
	return Record{}, fmt.Errorf("%w: the work's binding is gone", model.ErrNotFound)
}

// BindWork binds the work to remoteID on the tracker, as Bind does a manga.
// chapter is the progress the client worked out across the members; the
// server cannot, as chapter numbers of different sources do not compare.
// A work bound to another entry on the tracker must be unbound first.
func (s *Service) BindWork(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remoteID int64, private *bool, chapter float64) (WorkRecord, error) {
	t, err := s.tracker(tracker)
	if err != nil {
		return WorkRecord{}, err
	}
	if remoteID <= 0 {
		return WorkRecord{}, fmt.Errorf("%w: bad remote id", model.ErrInvalid)
	}
	if !validChapter(chapter) {
		return WorkRecord{}, fmt.Errorf("%w: bad chapter", model.ErrInvalid)
	}
	release, err := s.turn(ctx, writeKey{uid, tracker})
	if err != nil {
		return WorkRecord{}, err
	}
	defer release()
	// Before anything reaches the tracker.
	_, tracks, err := s.db.WorkTracks(ctx, uid, id)
	if err != nil {
		return WorkRecord{}, err
	}
	if slices.ContainsFunc(tracks, func(x model.Track) bool { return x.Tracker == tracker && x.RemoteID != remoteID }) {
		return WorkRecord{}, fmt.Errorf("%w: the work is bound to another entry on %s", model.ErrConflict, t.Info().Name)
	}
	read, err := s.db.WorkReadProgress(ctx, uid, id)
	if err != nil {
		return WorkRecord{}, err
	}
	read.Highest = chapter
	tr, err := s.bind(ctx, uid, t, remoteID, private, read)
	if err != nil {
		return WorkRecord{}, err
	}
	tr.UserID, tr.Tracker, tr.RemoteID = uid, tracker, remoteID
	return s.savedWork(ctx, uid, id, tr)
}

// UpdateWork changes the work's binding and the tracker's entry with it,
// starting from the entry as the tracker has it now: another work or
// client may have moved it since this work's records were saved.
func (s *Service) UpdateWork(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64, p Patch) (WorkRecord, error) {
	release, err := s.turn(ctx, writeKey{uid, tracker})
	if err != nil {
		return WorkRecord{}, err
	}
	defer release()
	tr, t, err := s.workBinding(ctx, uid, id, tracker, remote)
	if err != nil {
		return WorkRecord{}, err
	}
	if tr, err = s.update(ctx, uid, t, tr, p, true); err != nil {
		return WorkRecord{}, err
	}
	return s.savedWork(ctx, uid, id, tr)
}

// RefreshWork takes the tracker's entry over the work's binding.
func (s *Service) RefreshWork(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64) (WorkRecord, error) {
	release, err := s.turn(ctx, writeKey{uid, tracker})
	if err != nil {
		return WorkRecord{}, err
	}
	defer release()
	tr, t, err := s.workBinding(ctx, uid, id, tracker, remote)
	if err != nil {
		return WorkRecord{}, err
	}
	err = s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) (err error) {
		tr, err = s.fetch(ctx, ss, t, tr)
		return err
	})
	if err != nil {
		return WorkRecord{}, err
	}
	return s.savedWork(ctx, uid, id, tr)
}

// AdvanceWork moves the entry forward to chapter, and never back: it reads
// the entry from the tracker first, so progress made elsewhere (another
// client, the tracker's own site) is kept.
// An entry no longer on the user's list is not added again.
func (s *Service) AdvanceWork(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64, chapter float64) (WorkRecord, error) {
	if !validChapter(chapter) || chapter == 0 {
		return WorkRecord{}, fmt.Errorf("%w: bad chapter", model.ErrInvalid)
	}
	release, err := s.turn(ctx, writeKey{uid, tracker})
	if err != nil {
		return WorkRecord{}, err
	}
	defer release()
	tr, t, err := s.workBinding(ctx, uid, id, tracker, remote)
	if err != nil {
		return WorkRecord{}, err
	}
	info := t.Info()
	err = s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) error {
		cur, err := s.fetch(ctx, ss, t, tr)
		if err != nil {
			return err
		}
		to := chapter
		if cur.TotalChapters > 0 {
			to = math.Min(to, float64(cur.TotalChapters))
		}
		if to <= cur.LastChapterRead {
			tr = cur
			return nil
		}
		tr, err = t.Update(ctx, ss, s.progress(info, cur, to))
		return err
	})
	if err != nil {
		return WorkRecord{}, err
	}
	return s.savedWork(ctx, uid, id, tr)
}

// UnbindWork forgets the work's binding to remote on the tracker, also when
// it is one side of a conflict, and with deleteRemote removes the entry
// from the user's list on trackers that allow it. It returns the work's
// members.
func (s *Service) UnbindWork(ctx context.Context, uid model.UserID, id model.WorkID, tracker model.TrackerID, remote int64, deleteRemote bool) ([]model.MangaID, error) {
	t, err := s.tracker(tracker)
	if err != nil {
		return nil, fmt.Errorf("%w: tracker %d is not supported", model.ErrUnavailable, tracker)
	}
	release, err := s.turn(ctx, writeKey{uid, tracker})
	if err != nil {
		return nil, err
	}
	defer release()
	_, tracks, err := s.db.WorkTracks(ctx, uid, id)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(tracks, func(x model.Track) bool { return x.Tracker == tracker && x.RemoteID == remote })
	if i < 0 {
		return nil, fmt.Errorf("%w: the work is not bound to entry %d on %s", model.ErrNotFound, remote, t.Info().Name)
	}
	if deleteRemote && t.Info().Delete {
		if err := s.call(ctx, uid, t, func(ss Session, _ model.TrackerLogin) error { return t.Delete(ctx, ss, tracks[i]) }); err != nil {
			return nil, err
		}
	}
	return s.db.DeleteWorkTrack(ctx, uid, id, tracker, remote)
}

func validChapter(n float64) bool { return n >= 0 && !math.IsInf(n, 0) && !math.IsNaN(n) }
