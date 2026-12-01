package httpapi

import (
	"context"
	"math"
	"net"
	"net/http"
	"net/netip"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/auth"
)

// Each password check costs a full PBKDF2 run (tens of milliseconds of
// CPU), so unthrottled logins both allow online guessing and let anyone
// who can reach the server burn its CPU. Two limits apply:
//
//   - Failed logins are counted per client address. An address gets a
//     burst of loginBurst failures, then one more every loginRefill; past
//     that it is refused before any hashing. Successful logins cost
//     nothing, so a user who mistypes a few times is not locked out.
//   - At most verifySlots password checks run at once server-wide, so
//     even an attack from many addresses leaves CPU for everything else.
//
// The address is the TCP peer. Behind a reverse proxy every client shares
// the proxy's address and therefore its allowance; forwarded headers are
// not trusted because anyone can set them.
const (
	loginBurst   = 5
	loginRefill  = 20 * time.Second
	limiterSweep = 1024
)

var verifySlots = max(1, runtime.GOMAXPROCS(0)/2)

type loginLimiter struct {
	mu      sync.Mutex
	buckets map[netip.Prefix]*bucket
	swept   time.Time
	slots   chan struct{}
	now     func() time.Time
}

// bucket holds an address's failure allowance as of at.
type bucket struct {
	tokens float64
	at     time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{buckets: map[netip.Prefix]*bucket{}, slots: make(chan struct{}, verifySlots), now: time.Now}
}

// clientKey groups addresses one client can easily switch between: an
// IPv6 client usually holds a whole /64.
func clientKey(r *http.Request) netip.Prefix {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Prefix{}
	}
	a = a.Unmap().WithZone("")
	bits := 32
	if a.Is6() {
		bits = 64
	}
	p, _ := a.Prefix(bits)
	return p
}

// refill brings b up to date.
func refill(b *bucket, now time.Time) {
	b.tokens = min(loginBurst, b.tokens+float64(now.Sub(b.at))/float64(loginRefill))
	b.at = now
}

// reserve takes one attempt from key's allowance before the check runs,
// so concurrent attempts cannot all spend the same token. It returns how
// long to wait when none is left; zero means the attempt is reserved.
func (l *loginLimiter) reserve(key netip.Prefix) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// Buckets that refilled completely hold nothing worth keeping.
	if len(l.buckets) >= limiterSweep && now.Sub(l.swept) >= loginRefill {
		l.swept = now
		for k, b := range l.buckets {
			if refill(b, now); b.tokens >= loginBurst {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: loginBurst, at: now}
		l.buckets[key] = b
	}
	refill(b, now)
	if b.tokens < 1 {
		return time.Duration((1 - b.tokens) * float64(loginRefill))
	}
	b.tokens--
	return 0
}

// refund returns a reserved attempt that turned out not to be a failure.
func (l *loginLimiter) refund(key netip.Prefix) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b := l.buckets[key]; b != nil {
		b.tokens = min(loginBurst, b.tokens+1)
	}
}

// verify checks password against hash in one of the shared slots. With
// every slot taken it does not queue: the caller is told to retry.
func (l *loginLimiter) verify(ctx context.Context, hash, password string) (bool, error) {
	select {
	case l.slots <- struct{}{}:
	default:
		return false, &tooManyRequests{after: time.Second, msg: "server is busy checking passwords"}
	}
	defer func() { <-l.slots }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return auth.VerifyPassword(hash, password), nil
}

// tooManyRequests is a 429 with a Retry-After header.
type tooManyRequests struct {
	after time.Duration
	msg   string
}

func (e *tooManyRequests) Error() string { return e.msg }

func (e *tooManyRequests) write(w http.ResponseWriter) {
	secs := int(math.Ceil(e.after.Seconds()))
	w.Header().Set("Retry-After", strconv.Itoa(max(1, secs)))
	writeError(w, http.StatusTooManyRequests, api.CodeTooManyRequests, e.msg)
}

// checkPassword verifies a password a client submitted, under both
// limits. Unless it matches and valid is set, the attempt counts against
// the client's address. valid is false when the hash is a stand-in for an
// account that cannot log in, which must cost the same and still fail.
func (s *server) checkPassword(r *http.Request, hash, password string, valid bool) (bool, error) {
	key := clientKey(r)
	if wait := s.logins.reserve(key); wait > 0 {
		return false, &tooManyRequests{after: wait, msg: "too many failed attempts; try again later"}
	}
	ok, err := s.logins.verify(r.Context(), hash, password)
	ok = ok && valid
	if err != nil || ok {
		// Not a failed guess: either no check ran or it succeeded.
		s.logins.refund(key)
		return ok, err
	}
	s.log.Warn("password check failed", "path", r.URL.Path, "client", key.String())
	return false, nil
}
