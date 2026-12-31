package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

type ShelfPreview struct {
	ShelfResult
	Rules []ShelfRulePreview
}

type ShelfRulePreview struct {
	Matched, Unknown int
	Without          *int
	Missing          bool
}

// PreviewShelf evaluates a draft against one library snapshot, retaining
// only the overrides of the shelf being edited.
func (db *DB) PreviewShelf(ctx context.Context, uid model.UserID, id int64, match string, rules []ShelfRule) (ShelfPreview, error) {
	return db.PreviewShelfForDevice(ctx, uid, id, match, rules, ShelfScope{})
}

func (db *DB) PreviewShelfForDevice(ctx context.Context, uid model.UserID, id int64, match string, rules []ShelfRule, scope ShelfScope) (ShelfPreview, error) {
	if id < 0 {
		return ShelfPreview{}, fmt.Errorf("%w: negative shelf ID", model.ErrInvalid)
	}
	s := Shelf{ID: id, Match: match, Rules: rules}
	if err := validateShelfRules(s); err != nil {
		return ShelfPreview{}, err
	}
	raw, err := json.Marshal(rules)
	if err != nil {
		return ShelfPreview{}, err
	}
	var out ShelfPreview
	err = db.readTx(ctx, func(tx *sql.Tx) error {
		if id != 0 {
			system, err := shelfSystem(ctx, tx, uid, id)
			if err != nil {
				return err
			}
			s.System = system
			if system != "" {
				if err := validateSystemRules(s); err != nil {
					return err
				}
			}
		}
		missing, err := missingShelfRules(ctx, tx, uid, raw)
		if err != nil {
			return err
		}
		s.InvalidCategory = len(missing) != 0
		if !needsDownloadFiles(rules) {
			scope.CheckFile = nil
		}
		facts, err := scope.loadFacts(ctx, tx, uid, shelfRulesChapterMode(rules))
		if err != nil {
			return err
		}
		at := time.Now()
		out.ShelfResult = s.evaluate(facts, at, true)
		out.Rules, err = s.previewRules(ctx, facts, at, missing, len(out.Included))
		return err
	})
	return out, err
}

func (s Shelf) previewRules(ctx context.Context, facts []shelfFacts, at time.Time, missing map[int]bool, included int) ([]ShelfRulePreview, error) {
	stats := make([]ShelfRulePreview, len(s.Rules))
	for i := range s.Rules {
		stats[i].Missing = missing[i]
		if len(s.Rules) > 1 {
			stats[i].Without = new(included)
		}
	}
	// Count positive votes once per card. Removing a rule subtracts
	// its vote; unknown votes cannot satisfy either match mode.
	required := 1
	if s.Match == "all" {
		required = len(s.Rules) - 1
	}
	votes := make([]int, len(s.Rules))
	for j := range facts {
		f := &facts[j]
		yes := 0
		for i, r := range s.Rules {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			votes[i] = 0
			m := shelfUnknown
			if !stats[i].Missing {
				m = r.test(f, at)
			}
			switch m {
			case shelfYes:
				stats[i].Matched++
				votes[i] = 1
				yes++
			case shelfUnknown:
				stats[i].Unknown++
			}
		}
		if len(s.Rules) == 1 || s.overrideMode(f) != "" {
			continue
		}
		for i, vote := range votes {
			if len(missing) > 1 || len(missing) == 1 && !stats[i].Missing {
				continue
			}
			if yes-vote >= required {
				*stats[i].Without++
			}
		}
	}
	return stats, nil
}
