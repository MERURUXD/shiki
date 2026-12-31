package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/syncyomi"
)

var ErrSyncConflict = errors.New("syncyomi: library changed during sync, retry required")

// Compare with the preflight projection, not the last acknowledged cursor.
// A concurrent edit retains its local value and inherits the winning remote
// version, so the next delta can supersede it.
func (r *SyncRound) concurrent(b *mihon.Backup) map[string]bool {
	dirty := map[string]bool{}
	for _, m := range b.Manga {
		key := mangaKey(m)
		dirty["m"+key] = r.sent["m"+key].Value != r.mangaValue(m)
		for _, c := range m.Chapters {
			k := "c" + childKey(key, c.URL)
			prev, known := r.sent[k]
			// A catalog refresh can introduce a row with no personal edit.
			_, modified, _ := mihon.SyncVersion(c.Unknown, "chapter")
			dirty[k] = (known || modified != 0) && prev.Value != chapterValue(c)
		}
		for _, h := range m.History {
			k := "h" + childKey(key, h.URL)
			dirty[k] = r.sent[k].Value != strconv.FormatInt(h.LastRead, 10)
		}
	}
	return dirty
}

func disambiguateCategoryName(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for n := 2; ; n++ {
		candidate := base + " (" + strconv.Itoa(n) + ")"
		if !used[candidate] {
			return candidate
		}
	}
}

func (r *SyncRound) categories(ctx context.Context, s SyncTx, local, remote *mihon.Backup) error {
	ids, err := s.categoryIDs(ctx)
	if err != nil {
		return err
	}
	r.ids = ids
	if len(local.Categories) != len(r.Request.Backup.Categories) {
		return ErrSyncConflict
	}

	type localCat struct {
		id      int64
		name    string
		flags   int64
		uid     string
		deleted bool
	}
	locals := make([]localCat, len(local.Categories))
	byUID := make(map[string]int64, len(local.Categories))
	byName := make(map[string]int64, len(local.Categories))
	byLegacyName := make(map[string][]int64)
	localHasUID := make(map[int64]bool, len(local.Categories))

	for i, c := range local.Categories {
		id := c.Order
		c.Order = int64(i)
		stamp := r.sent["k"+ids[id]]
		if stamp.Value != categoryValue(c) {
			return ErrSyncConflict
		}
		locals[i] = localCat{id: id, name: c.Name, flags: c.Flags, uid: stamp.UID, deleted: stamp.Deleted}
		if stamp.UID != "" {
			byUID[stamp.UID] = id
			localHasUID[id] = true
		} else if !stamp.Deleted && stamp.Name != "" {
			byLegacyName[stamp.Name] = append(byLegacyName[stamp.Name], id)
		}
		if !locals[i].deleted {
			byName[c.Name] = id
		}
	}

	// Plan all category identities and resolved names in memory before touching
	// SQLite. Resolve by UID before falling back to names, never merging two
	// distinct non-empty UIDs, and disambiguate colliding names deterministically.
	type remotePlan struct {
		version      int64
		modified     int64
		uid          string
		targetID     int64
		resolvedName string
	}
	plans := make([]remotePlan, len(remote.Categories))
	seenOrder := make(map[int64]bool, len(remote.Categories))
	seenUID := make(map[string]bool, len(remote.Categories))
	claimed := make(map[int64]bool, len(remote.Categories))

	for i, c := range remote.Categories {
		if strings.TrimSpace(c.Name) == "" || seenOrder[c.Order] {
			return errors.New("invalid or ambiguous category")
		}
		seenOrder[c.Order] = true
		v, t, uid := mihon.SyncVersion(c.Unknown, "category")
		if uid != "" {
			if seenUID[uid] {
				return errors.New("duplicate category")
			}
			seenUID[uid] = true
		}
		plans[i] = remotePlan{version: v, modified: t, uid: uid}
		if uid != "" {
			if id := byUID[uid]; id != 0 {
				if claimed[id] {
					return errors.New("duplicate category")
				}
				plans[i].targetID = id
				claimed[id] = true
			}
		}
	}

	for i, c := range remote.Categories {
		if plans[i].targetID != 0 {
			continue
		}
		var id int64
		for _, candidate := range byLegacyName[c.Name] {
			if !claimed[candidate] {
				id = candidate
				break
			}
		}
		if id == 0 {
			if candidate := byName[c.Name]; candidate != 0 && !claimed[candidate] {
				// Never merge a remote UID onto a local category that already has a different UID.
				if plans[i].uid == "" || !localHasUID[candidate] {
					id = candidate
				}
			}
		}
		if id != 0 {
			plans[i].targetID = id
			claimed[id] = true
		}
	}

	// Unclaimed, non-deleted local categories keep their current names.
	usedNames := make(map[string]bool, len(local.Categories)+len(remote.Categories))
	for _, lc := range locals {
		if !claimed[lc.id] && !lc.deleted {
			usedNames[lc.name] = true
		}
	}

	finalName := make(map[int64]string, len(remote.Categories))
	for i, c := range remote.Categories {
		resolved := disambiguateCategoryName(c.Name, usedNames)
		usedNames[resolved] = true
		plans[i].resolvedName = resolved
		if plans[i].targetID != 0 {
			finalName[plans[i].targetID] = resolved
		}
	}

	// Vacate deleted rows and any claimed row whose name changes so swaps,
	// chain renames, disambiguation, and deleted-name reuse are atomic.
	for _, lc := range locals {
		name, matched := finalName[lc.id]
		if !matched && !lc.deleted {
			continue
		}
		if matched && name == lc.name {
			continue
		}
		if _, err = s.tx.ExecContext(ctx, `UPDATE category SET name=hex(randomblob(24)) WHERE user_id=? AND id=?`, s.userID, lc.id); err != nil {
			return err
		}
	}

	// Assign unique, contiguous sort ranks (0..N-1) while keeping unclaimed,
	// non-deleted local categories in their snapshot-relative positions and
	// filling vacated/claimed slots (then appending) with remote categories.
	retainedSort := make(map[int64]int, len(locals))
	remoteSort := make([]int, len(remote.Categories))
	nextSort := 0
	remoteIdx := 0
	for _, lc := range locals {
		if !claimed[lc.id] && !lc.deleted {
			retainedSort[lc.id] = nextSort
			nextSort++
			continue
		}
		if remoteIdx < len(remote.Categories) {
			remoteSort[remoteIdx] = nextSort
			remoteIdx++
			nextSort++
		}
	}
	for ; remoteIdx < len(remote.Categories); remoteIdx++ {
		remoteSort[remoteIdx] = nextSort
		nextSort++
	}

	for _, lc := range locals {
		sort, ok := retainedSort[lc.id]
		if !ok {
			continue
		}
		if _, err = s.tx.ExecContext(ctx, `UPDATE category SET sort=? WHERE user_id=? AND id=?`, sort, s.userID, lc.id); err != nil {
			return err
		}
		// Keep the persisted projection in step with the new snapshot index so
		// renumbering does not trigger a spurious local edit on the next round.
		key := "k" + ids[lc.id]
		if st, exists := r.sent[key]; exists {
			st.Value = categoryValue(mihon.Category{Order: int64(sort), Flags: lc.flags, Name: lc.name})
			r.sent[key] = st
		}
	}

	order := make(map[int64]int64, len(remote.Categories))
	live := make(map[int64]bool, len(remote.Categories))
	for i, c := range remote.Categories {
		p := plans[i]
		id := p.targetID
		sort := remoteSort[i]
		if id == 0 {
			var stable string
			err = s.tx.QueryRowContext(ctx, `INSERT INTO category(user_id,name,sort,flags,sync_id)
 VALUES(?,?,?,?,random()) RETURNING id,sync_id`, s.userID, p.resolvedName, sort, c.Flags).Scan(&id, &stable)
			if err != nil {
				return err
			}
			ids[id] = stable
		} else {
			if _, err = s.tx.ExecContext(ctx, `UPDATE category SET name=?,sort=?,flags=? WHERE user_id=? AND id=?`, p.resolvedName, sort, c.Flags, s.userID, id); err != nil {
				return err
			}
		}
		order[c.Order] = id
		live[id] = true
		origName := c.Name
		origOrder := c.Order
		c.Name = p.resolvedName
		c.Order = int64(sort)

		r.sent["k"+ids[id]] = syncStamp{Value: categoryValue(c), Version: p.version, Modified: p.modified, UID: p.uid, Name: origName, Order: origOrder}
	}
	for _, c := range local.Categories {
		if live[c.Order] {
			continue
		}
		// Only remove a category for a positive tombstone. A truncated or
		// restored library must not erase local categories by omission.
		st := r.sent["k"+ids[c.Order]]
		if !st.Deleted {
			st.Replaced = ""
			r.sent["k"+ids[c.Order]] = st
			continue
		}
		if _, err := deleteCategoryTx(ctx, s.tx, s.userID, model.CategoryID(c.Order)); err != nil {
			return err
		}
		delete(r.sent, "k"+ids[c.Order])
	}
	for _, m := range remote.Manga {
		for i, n := range m.Categories {
			if order[n] == 0 {
				return errors.New("unknown category")
			}
			m.Categories[i] = order[n]
		}
	}
	return nil
}

func (r *SyncRound) accept(b *mihon.Backup, dirty map[string]bool) map[string]bool {
	skip := map[string]bool{}
	for i := range b.Manga {
		m := &b.Manga[i]
		key := mangaKey(*m)
		skip[key] = dirty["m"+key]
		v, t, _ := mihon.SyncVersion(m.Unknown, "manga")
		r.sent["m"+key] = syncStamp{Value: r.mangaValue(*m), Version: v, Modified: t}
		m.Chapters = slices.DeleteFunc(m.Chapters, func(c mihon.Chapter) bool {
			k := "c" + childKey(key, c.URL)
			v, t, _ := mihon.SyncVersion(c.Unknown, "chapter")
			r.sent[k] = syncStamp{Value: chapterValue(c), Version: v, Modified: t}
			return dirty[k]
		})
		m.History = slices.DeleteFunc(m.History, func(h mihon.History) bool {
			k := "h" + childKey(key, h.URL)
			r.sent[k] = syncStamp{Value: strconv.FormatInt(h.LastRead, 10), Modified: h.LastRead / 1000}
			return dirty[k]
		})
	}
	return skip
}

// Tombstones clear only the embedded user's synchronized fields. Never
// delete catalog rows, other users' progress, residues or local sessions.
func (r *SyncRound) remove(ctx context.Context, s SyncTx, d mihon.Deletion, dirty map[string]bool) error {
	if d.Kind == "category" {
		for k, st := range r.sent {
			if k[0] == 'k' && d.Key == st.categoryKey() {
				st.Deleted = true
				r.sent[k] = st
			}
		}
		return nil
	}
	if d.Kind != "chapter" && d.Kind != "history" && d.Kind != "manga" {
		return nil
	}
	key, url, child := strings.Cut(d.Key, "\x1f")
	src, title, ok := strings.Cut(key, "|")
	source, err := strconv.ParseInt(src, 10, 64)
	if !ok || err != nil || title == "" || child != (d.Kind != "manga") {
		return errors.New("invalid deletion")
	}
	var mid int64
	err = s.tx.QueryRowContext(ctx, `SELECT m.id FROM manga m JOIN source_alias a ON a.source_id=m.source_id
 WHERE a.mihon_id=? AND m.url=?`, source, title).Scan(&mid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !child {
		if dirty["m"+key] {
			return ErrSyncConflict
		}
		for k, changed := range dirty {
			if changed && strings.HasPrefix(k[1:], key+"\x1f") {
				return ErrSyncConflict
			}
		}
		if _, err = s.tx.ExecContext(ctx, "DELETE FROM library_entry WHERE user_id=? AND manga_id=?", s.userID, mid); err != nil {
			return err
		}
		st := r.sent["m"+key]
		st.Deleted = true
		st.Value = r.mangaValue(mihon.Manga{})
		r.sent["m"+key] = st
		return nil
	}
	if d.Kind != "history" && !dirty["c"+d.Key] {
		_, err = s.tx.ExecContext(ctx, `UPDATE chapter_state SET read=0,bookmarked=0,last_page=0,updated_at=?
 WHERE user_id=? AND chapter_id IN (SELECT id FROM chapter WHERE manga_id=? AND url=?)`, now(), s.userID, mid, url)
		if err != nil {
			return err
		}
		k := "c" + d.Key
		st := r.sent[k]
		st.Deleted = true
		st.Value = chapterValue(mihon.Chapter{})
		r.sent[k] = st
	}
	if d.Kind != "chapter" && !dirty["h"+d.Key] {
		_, err = s.tx.ExecContext(ctx, `UPDATE chapter_state SET last_read_at=NULL,updated_at=?
 WHERE user_id=? AND chapter_id IN (SELECT id FROM chapter WHERE manga_id=? AND url=?)`, now(), s.userID, mid, url)
		if err != nil {
			return err
		}
		delete(r.sent, "h"+d.Key)
	}
	return nil
}

func (db *DB) CommitSync(ctx context.Context, r *SyncRound, res syncyomi.Response) error {
	return db.tx(ctx, func(tx *sql.Tx) error {
		s := SyncTx{tx, r.user}
		// Suppress the removal journal only within this writer transaction.
		var active int
		var curState []byte
		if err := tx.QueryRowContext(ctx, "UPDATE syncyomi SET active=0 WHERE user_id=? AND scope=? AND active RETURNING pending, state", r.user, r.scope).Scan(&active, &curState); err != nil {
			return err
		}
		// If syncyomi.state changed while this round was in flight (e.g. plugin
		// installation normalized source keys and cleared Stamp.Value), abort
		// with a retryable conflict. Rolling back the transaction preserves the
		// normalized state, old cursor, active=1, and pending=1 so the next
		// round retries cleanly with Full=true, Cursor=0.
		if len(r.prepared) > 0 && !bytes.Equal(curState, r.prepared) {
			return ErrSyncConflict
		}
		local, _, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		var removed bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM syncyomi_removal WHERE user_id=? AND scope=? AND id>?)", r.user, r.scope, r.high).Scan(&removed); err != nil {
			return err
		}
		if removed {
			return ErrSyncConflict
		}
		for _, k := range r.evict {
			delete(r.sent, k)
		}
		dirty := r.concurrent(local)
		if err = s.canonicalSyncKeys(ctx, res.Backup, dirty); err != nil {
			return err
		}
		for _, d := range res.Backup.Deletions {
			if err = r.remove(ctx, s, d, dirty); err != nil {
				return err
			}
		}
		b := &res.Backup.Backup
		if err = r.categories(ctx, s, local, b); err != nil {
			return err
		}
		skip := r.accept(b, dirty)
		if err = s.applySync(ctx, b, skip); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM syncyomi_removal WHERE user_id=? AND scope=? AND id<=?", r.user, r.scope, r.high); err != nil {
			return err
		}
		data, err := json.Marshal(r.sent)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE syncyomi SET active=1,state=?,cursor=?,pending=0 WHERE user_id=? AND scope=?", data, res.Cursor, r.user, r.scope)
		return err
	})
}
