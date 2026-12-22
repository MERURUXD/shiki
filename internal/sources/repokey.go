package sources

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/store"
)

// A repository publishes its public key as PublicKeyFile beside its index,
// so that admins can add it by URL alone. That trusts the key on first use:
// whoever controls the server at that moment chooses it, which is why the
// key is taken over HTTPS only, and why one given by the admin, obtained
// out of band, is stronger. Once pinned, a key is only ever replaced by
// TrustRepoKey, at the admin's request.

// PublicKeyFile is the file holding a repository's public key, as
// FormatPublicKey renders it, relative to the index.
const PublicKeyFile = "repo.pub"

const maxKeySize = 4 << 10

// ErrNoPublicKey reports that no usable public key could be discovered;
// the repository can still be added with its key given.
var ErrNoPublicKey = errors.New("no public key to discover")

// KeyChangedError reports an index that does not verify against the pinned
// key but does against the one the repository publishes now.
type KeyChangedError struct {
	RepoID            int64
	Pinned, Published ed25519.PublicKey
}

func (e *KeyChangedError) Error() string {
	return fmt.Sprintf("the repository's signing key changed from %s to %s; the pinned key was kept",
		Fingerprint(e.Pinned), Fingerprint(e.Published))
}

// Fingerprint is the short form of a key that admins compare.
func Fingerprint(k ed25519.PublicKey) string {
	sum := sha256.Sum256(k)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

var errInsecureRedirect = errors.New("redirected to a URL that is not https")

// repoClient returns a shallow copy of c that refuses downgrading an https
// repository (or an upgraded https hop) to non-https on redirect and preserves
// the default 10-redirect limit. Cross-host redirects (e.g. GitHub Releases to
// release-assets) and http-to-https upgrades are allowed; integrity is verified
// by the index signature and module/icon SHA-256 digests.
func repoClient(c *http.Client, baseURL string) (*http.Client, error) {
	base, err := url.Parse(baseURL)
	if err != nil || !isHTTPOrigin(base) {
		return nil, fmt.Errorf("%w: repository URL must be http(s)", model.ErrInvalid)
	}
	https := strings.EqualFold(base.Scheme, "https")
	strict := *c
	strict.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if https && !strings.EqualFold(req.URL.Scheme, "https") {
			return errInsecureRedirect
		}
		if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
			return errInsecureRedirect
		}
		if c.CheckRedirect != nil {
			return c.CheckRedirect(req, via)
		}
		if len(via) >= 10 { // net/http's own limit, which a CheckRedirect replaces
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &strict, nil
}

// discoverKey reads the key published beside the index. c must not leave HTTPS on redirect.
func discoverKey(ctx context.Context, c *http.Client, indexURL string) (ed25519.PublicKey, error) {
	u, err := resolve(indexURL, PublicKeyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoPublicKey, err)
	}
	b, err := fetch(ctx, c, u, maxKeySize)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoPublicKey, err)
	}
	key, err := ParsePublicKey(string(b))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoPublicKey, redactURL(u), err)
	}
	return key, nil
}

func isHTTPS(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && strings.EqualFold(u.Scheme, "https")
}

// AddRepo pins a repository to its key after its index verifies. An empty
// key is discovered, which needs HTTPS from the first request to the last
// redirect.
func (m *Manager) AddRepo(ctx context.Context, indexURL, key string) (store.Repo, Index, error) {
	var pub ed25519.PublicKey
	var err error
	if key != "" {
		if pub, err = ParsePublicKey(key); err != nil {
			return store.Repo{}, Index{}, fmt.Errorf("%w: %v", model.ErrInvalid, err)
		}
	}
	u, err := url.Parse(indexURL)
	if err != nil || !isHTTPOrigin(u) {
		return store.Repo{}, Index{}, fmt.Errorf("%w: repository URL must be http(s)", model.ErrInvalid)
	}
	if pub == nil && !strings.EqualFold(u.Scheme, "https") {
		return store.Repo{}, Index{}, fmt.Errorf("%w: the key is only taken over https", ErrNoPublicKey)
	}
	client, err := repoClient(m.cfg.HTTP, indexURL)
	if err != nil {
		return store.Repo{}, Index{}, err
	}
	// The index comes first, so that a wrong URL is reported as such.
	data, sig, err := fetchSigned(ctx, client, indexURL)
	if err != nil {
		if pub == nil && errors.Is(err, errInsecureRedirect) {
			err = fmt.Errorf("%w: %w", ErrNoPublicKey, err)
		}
		return store.Repo{}, Index{}, err
	}
	if pub == nil {
		if pub, err = discoverKey(ctx, client, indexURL); err != nil {
			return store.Repo{}, Index{}, err
		}
	}
	ix, err := verifyFetched(pub, data, sig)
	if err != nil {
		return store.Repo{}, Index{}, err
	}
	repo, err := m.cfg.DB.AddRepo(ctx, indexURL, ix.Name, pub, data, ix.Sequence)
	return repo, ix, err
}

// RefreshRepo fetches and verifies a repository's current index.
func (m *Manager) RefreshRepo(ctx context.Context, id int64) (store.Repo, Index, error) {
	repo, err := m.cfg.DB.Repo(ctx, id)
	if err != nil {
		return repo, Index{}, err
	}
	client, err := repoClient(m.cfg.HTTP, repo.URL)
	if err != nil {
		return repo, Index{}, err
	}
	data, sig, err := fetchSigned(ctx, client, repo.URL)
	if err != nil {
		return repo, Index{}, err
	}
	ix, err := verifyFetched(repo.PublicKey, data, sig)
	if err != nil {
		// A publisher that replaced its key is told apart from a bad
		// signature, for the admin to decide on.
		if isHTTPS(repo.URL) {
			now, kerr := discoverKey(ctx, client, repo.URL)
			if kerr == nil && !now.Equal(ed25519.PublicKey(repo.PublicKey)) {
				if _, verr := VerifyIndex(now, data, sig); verr == nil {
					err = &KeyChangedError{RepoID: id, Pinned: repo.PublicKey, Published: now}
				}
			}
		}
		return repo, Index{}, err
	}
	// An index older than one already accepted, though validly signed, is
	// refused there: it may be replayed to bring back replaced plugins.
	if err := m.cfg.DB.SetRepoIndex(ctx, id, repo.PublicKey, ix.Name, data, ix.Sequence); err != nil {
		return repo, Index{}, err
	}
	repo.Name, repo.Index, repo.IndexSequence = ix.Name, data, ix.Sequence
	return repo, ix, nil
}

// TrustRepoKey replaces the pinned key, at the admin's request, once the
// current index verifies against the new one. replaces is the key the
// admin saw pinned.
func (m *Manager) TrustRepoKey(ctx context.Context, id int64, key, replaces string) (store.Repo, error) {
	pub, err := ParsePublicKey(key)
	if err != nil {
		return store.Repo{}, fmt.Errorf("%w: %v", model.ErrInvalid, err)
	}
	old, err := ParsePublicKey(replaces)
	if err != nil {
		return store.Repo{}, fmt.Errorf("%w: replaces: %v", model.ErrInvalid, err)
	}
	repo, err := m.cfg.DB.Repo(ctx, id)
	if err != nil {
		return repo, err
	}
	client, err := repoClient(m.cfg.HTTP, repo.URL)
	if err != nil {
		return repo, err
	}
	data, sig, err := fetchSigned(ctx, client, repo.URL)
	if err != nil {
		return repo, err
	}
	ix, err := verifyFetched(pub, data, sig)
	if err != nil {
		return repo, err
	}
	if repo, err = m.cfg.DB.SetRepoKey(ctx, id, old, pub, ix.Name, data, ix.Sequence); err != nil {
		return repo, err
	}
	m.log.Info("repository key replaced", "repo", id, "old", Fingerprint(old), "new", Fingerprint(pub))
	return repo, nil
}

func fetchSigned(ctx context.Context, c *http.Client, indexURL string) (data, sig []byte, err error) {
	if data, err = fetch(ctx, c, indexURL, maxIndexSize); err != nil {
		return nil, nil, err
	}
	sig, err = fetch(ctx, c, indexURL+".sig", 4<<10)
	return data, sig, err
}

func verifyFetched(pub ed25519.PublicKey, data, sig []byte) (Index, error) {
	ix, err := VerifyIndex(pub, data, sig)
	if err != nil {
		return Index{}, fmt.Errorf("%w: %v", model.ErrInvalid, err)
	}
	return ix, nil
}
