package backup

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

// Suwayomi's chapter meta is shared by all of its accounts, so Sukimi
// appends the account number to its per-account chapter keys there. Shiki's
// meta already belongs to one user and Sukimi reads these keys bare.
var accountKeyed = []string{"sukimi.pageBookmarks"}

// accountOf returns the account number a per-account chapter key carries.
func accountOf(key string) (int64, bool) {
	for _, base := range accountKeyed {
		if rest, ok := strings.CutPrefix(key, base+"."); ok {
			n, err := strconv.ParseInt(rest, 10, 64)
			if err == nil && n >= 0 && strconv.FormatInt(n, 10) == rest {
				return n, true
			}
		}
	}
	return 0, false
}

// MetaAccounts lists, in ascending order, the Suwayomi account numbers
// that per-account chapter keys in b carry. An empty result means the
// backup has no numbered Sukimi bookmarks: no account is implied.
func MetaAccounts(b *mihon.Backup) []int64 {
	seen := map[int64]bool{}
	for _, m := range b.Manga {
		for _, c := range m.Chapters {
			for k := range c.Meta {
				if n, ok := accountOf(k); ok {
					seen[n] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// withBareKeys returns kv with a bare copy of each per-account key of
// account added. The numbered keys stay, so an export restored into
// Suwayomi still has them.
func withBareKeys(kv map[string]string, account int64) map[string]string {
	var out map[string]string
	for k, v := range kv {
		if n, ok := accountOf(k); ok && n == account {
			if out == nil {
				out = maps.Clone(kv)
			}
			out[k[:strings.LastIndexByte(k, '.')]] = v
		}
	}
	if out == nil {
		return kv
	}
	return out
}
