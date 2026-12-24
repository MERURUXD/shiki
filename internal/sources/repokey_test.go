package sources_test

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	"github.com/MERURUXD/shiki/internal/sources"
)

const keyPath = "/repo/repo.pub"

// publishKey serves k as the repository's repo.pub.
func (r *repo) publishKey(k string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.file[keyPath] = []byte(k + "\n")
}

// rekey signs everything published from now on with a new key.
func (r *repo) rekey() {
	r.t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.key, r.pub = priv, sources.FormatPublicKey(pub)
}

func pinned(t *testing.T, e *env, id int64) string {
	t.Helper()
	repo, err := e.db.Repo(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return sources.FormatPublicKey(repo.PublicKey)
}

func TestAddRepoByURL(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	other, _, _ := ed25519.GenerateKey(nil)
	wrong := sources.FormatPublicKey(other)
	v1 := plugintest.Fiction(t, nil)

	// Each case spoils one thing about a repository that publishes its key.
	for name, tc := range map[string]struct {
		spoil func(r *repo)
		want  error
	}{
		"no key":        {func(r *repo) { delete(r.file, keyPath) }, sources.ErrNoPublicKey},
		"not a key":     {func(r *repo) { r.file[keyPath] = []byte("ed25519:AAAA") }, sources.ErrNoPublicKey},
		"huge key":      {func(r *repo) { r.file[keyPath] = make([]byte, 1<<20) }, sources.ErrNoPublicKey},
		"another's key": {func(r *repo) { r.file[keyPath] = []byte(wrong) }, model.ErrInvalid},
		"bad signature": {func(r *repo) { r.file["/repo/index.json"] = append(r.file["/repo/index.json"], ' ') }, model.ErrInvalid},
	} {
		r := newRepoOn(t, httptest.NewTLSServer)
		r.publish(e.rt, v1)
		r.publishKey(r.pub)
		tc.spoil(r)
		if _, _, err := e.m.AddRepo(e.ctx, r.url(), ""); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	unsigned := newRepoOn(t, httptest.NewTLSServer)
	unsigned.publish(e.rt, v1)
	unsigned.publishKey(unsigned.pub)
	delete(unsigned.file, "/repo/index.json.sig")
	var fe *sources.FetchError
	if _, _, err := e.m.AddRepo(e.ctx, unsigned.url(), ""); !errors.As(err, &fe) || errors.Is(err, sources.ErrNoPublicKey) {
		t.Errorf("unsigned: %v", err)
	}

	// The key is never taken over plain HTTP, whether the URL asks for it
	// or a redirect leads there; a given key still works.
	plain := newRepo(t)
	plain.publish(e.rt, v1)
	plain.publishKey(plain.pub)
	if _, _, err := e.m.AddRepo(e.ctx, plain.url(), ""); !errors.Is(err, sources.ErrNoPublicKey) {
		t.Errorf("http URL: %v", err)
	}
	for _, path := range []string{"/repo/index.json", "/repo/index.json.sig", keyPath} {
		r := newRepoOn(t, httptest.NewTLSServer)
		r.publish(e.rt, v1)
		r.publishKey(r.pub)
		to := newRepo(t)
		to.publish(e.rt, v1)
		to.file = maps.Clone(r.file)
		r.redirect = map[string]string{path: to.srv.URL + path}
		if _, _, err := e.m.AddRepo(e.ctx, r.url(), ""); !errors.Is(err, sources.ErrNoPublicKey) {
			t.Errorf("redirect of %s to http: %v", path, err)
		}
	}
	if repos, err := e.db.Repos(e.ctx); err != nil || len(repos) != 0 {
		t.Fatalf("repositories kept from refused adds: %v, %v", repos, err)
	}

	r := newRepoOn(t, httptest.NewTLSServer)
	r.publish(e.rt, v1)
	r.publishKey(r.pub)
	// A redirect that stays on HTTPS is followed.
	r.file["/elsewhere/repo.pub"] = r.file[keyPath]
	r.redirect = map[string]string{keyPath: "/elsewhere/repo.pub"}
	repo, _, err := e.m.AddRepo(e.ctx, r.url(), "")
	if err != nil || sources.FormatPublicKey(repo.PublicKey) != r.pub {
		t.Fatalf("add by URL = %v", err)
	}
	if inst, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); err != nil || inst.Manifest.Version != "1.0.0" {
		t.Fatalf("install = %v", err)
	}
	// Adding the URL again does not replace the pin.
	first := r.pub
	r.redirect = nil // publish replaces the file the redirect leads to
	r.rekey()
	r.publish(e.rt, v1)
	r.publishKey(r.pub)
	if _, _, err := e.m.AddRepo(e.ctx, r.url(), ""); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("add again = %v", err)
	}
	if got := pinned(t, e, repo.ID); got != first {
		t.Fatalf("pin replaced by %s", got)
	}
}

func TestRepoKeyRotation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v1 := plugintest.Fiction(t, nil)
	v2 := plugintest.Fiction(t, map[string]string{"version": "1.1.0"})
	r := newRepoOn(t, httptest.NewTLSServer)
	r.publish(e.rt, v1)
	r.publishKey(r.pub)
	repo, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); err != nil {
		t.Fatal(err)
	}
	old := r.pub

	// A newly published key alone changes nothing while the pinned one
	// still signs.
	oldKey := r.key
	r.rekey()
	next, nextKey := r.pub, r.key
	r.key = oldKey
	r.publish(e.rt, v1)
	r.publishKey(next)
	if _, _, err := e.m.RefreshRepo(e.ctx, repo.ID); err != nil {
		t.Fatalf("refresh with a key announced early: %v", err)
	}
	before, err := e.db.Repo(e.ctx, repo.ID)
	if err != nil {
		t.Fatal(err)
	}

	r.key = nextKey
	r.publish(e.rt, v2)
	// Without a published key there is nothing to offer: a bad signature.
	var changed *sources.KeyChangedError
	if _, _, err := e.m.RefreshRepo(e.ctx, repo.ID); !errors.Is(err, model.ErrInvalid) || errors.As(err, &changed) {
		t.Fatalf("refresh without repo.pub = %v", err)
	}
	r.publishKey(next)
	for what, err := range map[string]error{
		"refresh": func() error { _, _, err := e.m.RefreshRepo(e.ctx, repo.ID); return err }(),
		"install": func() error { _, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); return err }(),
		"update":  func() error { _, err := e.m.UpdatePlugin(e.ctx, "fiction"); return err }(),
	} {
		changed = nil
		if !errors.As(err, &changed) || changed.RepoID != repo.ID ||
			sources.FormatPublicKey(changed.Pinned) != old || sources.FormatPublicKey(changed.Published) != next {
			t.Fatalf("%s after rotation = %v", what, err)
		}
	}
	after, err := e.db.Repo(e.ctx, repo.ID)
	if err != nil || pinned(t, e, repo.ID) != old || string(after.Index) != string(before.Index) {
		t.Fatalf("a refused refresh changed the repository: %v", err)
	}

	other, _, _ := ed25519.GenerateKey(nil)
	if _, err := e.m.TrustRepoKey(e.ctx, repo.ID, next, sources.FormatPublicKey(other)); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("replacing a key that is not pinned = %v", err)
	}
	if _, err := e.m.TrustRepoKey(e.ctx, repo.ID, sources.FormatPublicKey(other), old); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("trusting a key that did not sign = %v", err)
	}
	if _, err := e.m.TrustRepoKey(e.ctx, repo.ID+1, next, old); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("unknown repository = %v", err)
	}
	if got := pinned(t, e, repo.ID); got != old {
		t.Fatalf("pin replaced by %s", got)
	}
	if _, err := e.m.TrustRepoKey(e.ctx, repo.ID, next, old); err != nil {
		t.Fatal(err)
	}
	if inst, err := e.m.UpdatePlugin(e.ctx, "fiction"); err != nil || inst.Manifest.Version != "1.1.0" || pinned(t, e, repo.ID) != next {
		t.Fatalf("update after accepting the key = %v", err)
	}
	// An index verified against the replaced key can no longer be stored.
	oldPub, err := sources.ParsePublicKey(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.SetRepoIndex(e.ctx, repo.ID, oldPub, "stale", before.Index, 0); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("storing a stale index = %v", err)
	}
}

// Over plain HTTP the published key proves nothing, so a change is only a
// bad signature; the admin can still replace the key by hand.
func TestRepoKeyRotationOverHTTP(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := newRepo(t)
	v1 := plugintest.Fiction(t, nil)
	r.publish(e.rt, v1)
	repo, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
	if err != nil {
		t.Fatal(err)
	}
	old := r.pub
	r.rekey()
	r.publish(e.rt, v1)
	r.publishKey(r.pub)
	var changed *sources.KeyChangedError
	if _, _, err := e.m.RefreshRepo(e.ctx, repo.ID); !errors.Is(err, model.ErrInvalid) || errors.As(err, &changed) {
		t.Fatalf("refresh = %v", err)
	}
	if _, err := e.m.TrustRepoKey(e.ctx, repo.ID, r.pub, old); err != nil {
		t.Fatal(err)
	}
}

// TestRepoIndexSequence: once a repository served an index with a
// sequence, an older one, though validly signed, is refused, and so is one
// without a sequence; the stored index stays, and nothing older installs.
func TestRepoIndexSequence(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	v1 := plugintest.Fiction(t, nil)
	v2 := plugintest.Fiction(t, map[string]string{"version": "1.1.0"})
	r := newRepo(t)
	r.publish(e.rt, v1) // from before sequences
	repo, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
	if err != nil || repo.IndexSequence != 0 {
		t.Fatalf("add legacy repository = %+v, %v", repo, err)
	}
	if _, _, err := e.m.RefreshRepo(e.ctx, repo.ID); err != nil {
		t.Fatalf("refresh of a repository that never served a sequence: %v", err)
	}
	refresh := func(seq int64, builds ...[]byte) error {
		t.Helper()
		r.seq = seq
		r.publish(e.rt, builds...)
		_, _, err := e.m.RefreshRepo(e.ctx, repo.ID)
		return err
	}
	if err := refresh(5, v1); err != nil {
		t.Fatalf("first index with a sequence: %v", err)
	}
	old := r.file // signed, sequence 5, lists 1.0.0
	if err := refresh(7, v2); err != nil {
		t.Fatalf("increasing sequence: %v", err)
	}
	if err := refresh(7, v2); err != nil {
		t.Fatalf("the same sequence again: %v", err)
	}
	stored, err := e.db.Repo(e.ctx, repo.ID)
	if err != nil || stored.IndexSequence != 7 {
		t.Fatalf("stored = %+v, %v", stored, err)
	}

	r.mu.Lock()
	r.file = old
	r.mu.Unlock()
	_, _, err = e.m.RefreshRepo(e.ctx, repo.ID)
	if !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "sequence 5 is older than 7") {
		t.Fatalf("replayed older index = %v", err)
	}
	if _, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("install from a replayed index = %v", err)
	}
	if err := refresh(0, v1); !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "has none") {
		t.Fatalf("index without a sequence after one with = %v", err)
	}
	after, err := e.db.Repo(e.ctx, repo.ID)
	if err != nil || after.IndexSequence != 7 || string(after.Index) != string(stored.Index) {
		t.Fatalf("a refused index changed the repository: %+v, %v", after, err)
	}
	if ix := sources.StoredIndex(after); len(ix.Plugins) != 1 || ix.Plugins[0].Version != "1.1.0" || ix.Sequence != 7 {
		t.Fatalf("stored index = %+v", ix)
	}

	// The sequence is signed: changed after signing, the index is refused
	// as a bad signature.
	r.seq = 9
	r.publish(e.rt, v2)
	r.mu.Lock()
	r.file["/repo/index.json"] = bytes.Replace(r.file["/repo/index.json"], []byte(`"sequence": 9`), []byte(`"sequence": 10`), 1)
	r.mu.Unlock()
	if _, _, err := e.m.RefreshRepo(e.ctx, repo.ID); !errors.Is(err, model.ErrInvalid) || !strings.Contains(err.Error(), "signature") {
		t.Fatalf("index with its sequence changed = %v", err)
	}
	if err := refresh(-1, v2); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("negative sequence = %v", err)
	}
}
