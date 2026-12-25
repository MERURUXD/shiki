package shiki

import (
	"context"
	"time"
)

// libraryUpdateTask names the scheduled library update in the database,
// which remembers when it last started.
const libraryUpdateTask = "library.update"

func (s *Server) lastScheduledUpdate() (time.Time, bool) {
	at, ok, err := s.db.TaskRun(context.Background(), libraryUpdateTask)
	if err != nil {
		s.log.Warn("reading when the library was last updated failed", "err", err)
		return time.Now(), true // try again after a full period
	}
	return at, ok
}

// scheduledUpdate refreshes what each user's update of their whole library
// would. Its start is recorded first, so a server stopped in the middle
// waits a full period instead of asking every site again at once; a run
// that fails puts the previous time back, so the schedule retries it soon.
func (s *Server) scheduledUpdate(ctx context.Context) error {
	prev, ran, err := s.db.TaskRun(ctx, libraryUpdateTask)
	if err == nil {
		err = s.db.SetTaskRun(ctx, libraryUpdateTask, time.Now())
	}
	if err != nil {
		s.log.Error("scheduled library update failed", "err", err)
		return err
	}
	ids, err := s.settings.ScheduledUpdateTargets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("scheduled library update failed", "err", err)
			s.undoTaskRun(prev, ran)
		}
		return err
	}
	rep, err := s.api.UpdateEveryLibrary(ctx, ids)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("scheduled library update failed", "err", err)
			s.undoTaskRun(prev, ran)
		}
		return err
	}
	skipped := 0
	for _, f := range rep.Failed {
		if f.Skipped {
			// The manager logs one line per source for these.
			skipped++
		}
	}
	s.log.Info("scheduled library update done", "manga", len(ids), "refreshed", rep.Refreshed,
		"newChapters", rep.NewChapters, "unavailable", rep.Unavailable, "failed", len(rep.Failed)-skipped, "skipped", skipped)
	for _, f := range rep.Failed {
		if f.Skipped {
			continue
		}
		s.log.Warn("scheduled update of a manga failed", "manga", f.Manga.ID, "err", f.Err)
	}
	return nil
}

func (s *Server) undoTaskRun(prev time.Time, ran bool) {
	ctx := context.Background()
	var err error
	if ran {
		err = s.db.SetTaskRun(ctx, libraryUpdateTask, prev)
	} else {
		err = s.db.DeleteTaskRun(ctx, libraryUpdateTask)
	}
	if err != nil {
		s.log.Warn("could not reschedule the failed library update", "err", err)
	}
}
