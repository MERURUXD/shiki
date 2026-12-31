package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/syncyomi"
)

var ErrSyncConsent = errors.New("syncyomi: confirm sharing the local library and reading history with this server and key")

// A stamp holds only the personal fields we compare. Source metadata,
// backup residue and tracker credentials never enter the checkpoint.
type syncStamp struct {
	Value             string
	Version, Modified int64
	Replaced          string `json:",omitempty"`
	Name              string `json:",omitempty"`
	UID               string `json:",omitempty"`
	Order             int64  `json:",omitempty"`
	Deleted           bool   `json:",omitempty"`
	Emit              bool   `json:",omitempty"`
}
type syncIndex map[string]syncStamp

type SyncRound struct {
	Request  syncyomi.Request
	user     model.UserID
	scope    []byte
	sent     syncIndex
	prepared []byte
	evict    []string
	high     int64
	ids      map[int64]string
}

func (db *DB) SyncCoverage(ctx context.Context, user model.UserID) (mapped, skipped, categories int, err error) {
	err = db.readTx(ctx, func(tx *sql.Tx) error {
		b, n, e := (SyncTx{tx, user}).Snapshot(ctx)
		if e != nil {
			return e
		}
		mapped, skipped, categories = len(b.Manga), n, len(b.Categories)
		return nil
	})
	return
}

// The host has one active target. Switching back also requires confirmation.
func (db *DB) SyncDevice(ctx context.Context, user model.UserID, scope []byte, confirm bool) (string, error) {
	var device string
	err := db.tx(ctx, func(tx *sql.Tx) error {
		var active bool
		err := tx.QueryRowContext(ctx, "SELECT device,active FROM syncyomi WHERE user_id=? AND scope=?", user, scope).Scan(&device, &active)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if active {
			return nil
		}
		if !confirm {
			return ErrSyncConsent
		}
		if _, err = tx.ExecContext(ctx, "UPDATE syncyomi SET active=0 WHERE user_id=?", user); err != nil {
			return err
		}
		var id [16]byte
		rand.Read(id[:])
		id[6] = id[6]&15 | 64
		id[8] = id[8]&63 | 128
		return tx.QueryRowContext(ctx, `INSERT INTO syncyomi(user_id,scope,device,active) VALUES(?,?,?,1)
 ON CONFLICT(user_id,scope) DO UPDATE SET active=1,pending=1 RETURNING device`, user, scope, fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])).Scan(&device)
	})
	return device, err
}

func mangaKey(m mihon.Manga) string   { return strconv.FormatInt(m.Source, 10) + "|" + m.URL }
func childKey(key, url string) string { return key + "\x1f" + url }
func (r *SyncRound) mangaValue(m mihon.Manga) string {
	ids := make([]string, 0, len(m.Categories))
	for _, id := range m.Categories {
		ids = append(ids, r.ids[id])
	}
	slices.Sort(ids)
	return fmt.Sprint(m.Favorite, ids)
}
func chapterValue(c mihon.Chapter) string   { return fmt.Sprint(c.Read, c.Bookmark, c.LastPageRead) }
func categoryValue(c mihon.Category) string { return fmt.Sprintf("%d/%d/%s", c.Order, c.Flags, c.Name) }

func (s SyncTx) categoryIDs(ctx context.Context) (map[int64]string, error) {
	rows, err := s.tx.QueryContext(ctx, "SELECT id,sync_id FROM category WHERE user_id=?", s.userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := map[int64]string{}
	for rows.Next() {
		var id int64
		var key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		ids[id] = key
	}
	return ids, rows.Err()
}

func (idx syncIndex) stamp(key, value string, modified int64, uid string) (syncStamp, bool) {
	st, ok := idx[key]
	changed := !ok || st.Value != value
	if changed {
		st.Value = value
		st.Version++
		st.Modified = modified
		st.Deleted = false
		st.Emit = false
		if !ok {
			st.UID = uid
		}
		idx[key] = st
	}
	return st, changed
}

func (r *SyncRound) build(b *mihon.Backup, ids map[int64]string, removed map[string]int64) error {
	r.ids = ids
	out := &mihon.SyncBackup{}
	r.Request.Backup = out
	now := time.Now().Unix()
	orders := map[int64]int64{}
	for i, c := range b.Categories {
		id := ids[c.Order]
		localID := c.Order
		c.Order = int64(i)
		st, changed := r.sent.stamp("k"+id, categoryValue(c), now, id)
		if changed {
			if st.UID == "" && st.Name != "" && st.Name != c.Name {
				st.Replaced = st.categoryKey()
				st.UID = id
			}
			// Order doubles as the reference in a backup. Give independently
			// created categories at the same rank different wire references.
			n, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return err
			}
			st.Order = (int64(i)+1)<<16 | (n & 0xffff)
			r.sent["k"+id] = st
		}
		if st.Replaced != "" {
			r.Request.Deletions = append(r.Request.Deletions, mihon.Deletion{Kind: "category", Key: st.Replaced, At: st.Modified})
		}
		c.Order = st.Order
		orders[localID] = c.Order
		c.Unknown = mihon.SetSyncVersion(nil, "category", st.Version, st.Modified, st.UID)
		out.Categories = append(out.Categories, c)
	}
	for _, m := range b.Manga {
		key := mangaKey(m)
		if !validSyncKey(key) || strings.Contains(key, "\x1f") || m.URL == "" {
			return errors.New("invalid manga key")
		}
		modified := now
		if at := removed["m"+key]; at != 0 && !m.Favorite {
			modified = at
		}
		st, changed := r.sent.stamp("m"+key, r.mangaValue(m), modified, "")
		emitManga := st.Emit
		delete(removed, "m"+key)
		deleted := st.Deleted
		childEdit := false
		m.Unknown = mihon.SetSyncVersion(nil, "manga", st.Version, st.Modified, "")
		m.Categories = slices.Clone(m.Categories)
		for i, id := range m.Categories {
			m.Categories[i] = orders[id]
		}
		chapters, history := m.Chapters, m.History
		m.Chapters, m.History = nil, nil
		var clearEmit []string
		for _, c := range chapters {
			k := childKey(key, c.URL)
			if !validSyncKey(k) || c.URL == "" {
				return errors.New("invalid chapter key")
			}
			_, modified, _ := mihon.SyncVersion(c.Unknown, "chapter")
			_, known := r.sent["c"+k]
			stamp, dirty := r.sent.stamp("c"+k, chapterValue(c), modified, "")
			if !known && modified == 0 {
				// An untouched catalog chapter must lose to existing personal state.
				stamp.Version = 0
				r.sent["c"+k] = stamp
			}
			childEdit = childEdit || (dirty && modified > 0)
			if (dirty || stamp.Emit || r.Request.Full) && !stamp.Deleted {
				c.Unknown = mihon.SetSyncVersion(nil, "chapter", stamp.Version, stamp.Modified, "")
				m.Chapters = append(m.Chapters, c)
				if stamp.Emit {
					clearEmit = append(clearEmit, "c"+k)
				}
			}
		}
		for _, h := range history {
			k := childKey(key, h.URL)
			delete(removed, "h"+k)
			stamp, dirty := r.sent.stamp("h"+k, strconv.FormatInt(h.LastRead, 10), h.LastRead/1000, "")
			childEdit = childEdit || dirty
			if dirty || stamp.Emit || r.Request.Full {
				m.History = append(m.History, h)
				if stamp.Emit {
					clearEmit = append(clearEmit, "h"+k)
				}
			}
		}
		if deleted {
			if !childEdit {
				continue
			}
			st.Deleted = false
			st.Version++
			st.Modified = now
			r.sent["m"+key] = st
			m.Unknown = mihon.SetSyncVersion(nil, "manga", st.Version, st.Modified, "")
		}
		if changed || emitManga || r.Request.Full || len(m.Chapters)+len(m.History) > 0 {
			if emitManga {
				st.Emit = false
				r.sent["m"+key] = st
			}
			for _, k := range clearEmit {
				s := r.sent[k]
				s.Emit = false
				r.sent[k] = s
			}
			out.Manga = append(out.Manga, m)
		}
	}
	if len(out.Manga) > 0 {
		out.Sources = b.Sources
	}
	for k, at := range removed {
		st, ok := r.sent[k]
		if !ok {
			continue
		}
		key := k[1:]
		switch k[0] {
		case 'm':
			src, url, ok := strings.Cut(key, "|")
			if !ok {
				return errors.New("invalid removal")
			}
			id, err := strconv.ParseInt(src, 10, 64)
			if err != nil {
				return err
			}
			m := mihon.Manga{Source: id, URL: url}
			st, _ = r.sent.stamp(k, r.mangaValue(m), at, "")
			if st.Emit {
				st.Emit = false
				r.sent[k] = st
			}
			m.Unknown = mihon.SetSyncVersion(nil, "manga", st.Version, st.Modified, "")
			out.Manga = append(out.Manga, m)
		case 'k':
			if st.Replaced != "" {
				r.Request.Deletions = append(r.Request.Deletions, mihon.Deletion{Kind: "category", Key: st.Replaced, At: at})
			}
			r.Request.Deletions = append(r.Request.Deletions, mihon.Deletion{Kind: "category", Key: st.categoryKey(), At: at})
			r.evict = append(r.evict, k)
		case 'h':
			r.Request.Deletions = append(r.Request.Deletions, mihon.Deletion{Kind: "history", Key: key, At: at})
			r.evict = append(r.evict, k)
		}
	}
	return nil
}
func (st syncStamp) categoryKey() string {
	if st.UID != "" {
		return "uid:" + st.UID
	}
	return "name:" + st.Name
}

func validSyncKey(key string) bool {
	return len(key) > 0 && len(key) <= 4096 && !strings.ContainsRune(key, 0)
}

// Persist the exact versions before sending. After an ambiguous failure
// we re-send a full projection with the same versions from cursor zero.
func (db *DB) PrepareSync(ctx context.Context, user model.UserID, scope []byte) (*SyncRound, error) {
	r := &SyncRound{user: user, scope: scope, sent: syncIndex{}}
	var origState []byte
	err := db.readTx(ctx, func(tx *sql.Tx) error {
		var data []byte
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT cursor,pending,state FROM syncyomi WHERE user_id=? AND scope=? AND active`, user, scope).Scan(&r.Request.Cursor, &pending, &data); err != nil {
			return err
		}
		origState = bytes.Clone(data)
		if len(data) > 0 {
			if err := json.Unmarshal(data, &r.sent); err != nil {
				return err
			}
		}
		r.Request.Full = pending || r.Request.Cursor == 0
		if pending {
			r.Request.Cursor = 0
		}
		s := SyncTx{tx, user}
		b, _, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		ids, err := s.categoryIDs(ctx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT id,kind,key,at FROM syncyomi_removal WHERE user_id=? AND scope=? ORDER BY id", user, scope)
		if err != nil {
			return err
		}
		defer rows.Close()
		removed := map[string]int64{}
		for rows.Next() {
			var kind, key string
			var at int64
			if err = rows.Scan(&r.high, &kind, &key, &at); err != nil {
				return err
			}
			removed[map[string]string{"category": "k", "manga": "m", "history": "h"}[kind]+key] = at
		}
		if err = rows.Err(); err != nil {
			return err
		}
		return r.build(b, ids, removed)
	})
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(r.sent)
	if err != nil {
		return nil, err
	}
	res, err := db.w.ExecContext(ctx, "UPDATE syncyomi SET state=?,pending=1 WHERE user_id=? AND scope=? AND active AND state IS ?", data, user, scope, origState)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrSyncConflict
	}
	r.prepared = data
	return r, nil
}
