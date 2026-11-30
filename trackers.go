package shiki

import "github.com/MERURUXD/shiki/internal/tracking"

// Shiki's apps on the trackers. Until one is registered its tracker takes
// only tokens users paste; the AniList token page and Bangumi's personal
// access tokens give those.
const (
	aniListClientID = ""
	bangumiClientID = ""
	bangumiRedirect = "http://127.0.0.1:4581/tracker/bangumi"
)

// bangumiSecret goes with bangumiClientID; where it comes from is not
// settled yet.
var bangumiSecret = ""

// trackers are the real trackers. Tests build their own against local
// stand-ins (package trackingtest), so nothing here is reached from tests.
func trackers() []tracking.Tracker {
	// Bangumi asks API users for a User-Agent naming the app.
	ua := "shiki/" + Version
	al := tracking.AniListEndpoints()
	al.ClientID, al.UA = aniListClientID, ua
	bgm := tracking.BangumiEndpoints()
	bgm.ClientID, bgm.Secret, bgm.RedirectURL, bgm.UA = bangumiClientID, bangumiSecret, bangumiRedirect, ua
	return []tracking.Tracker{tracking.NewAniList(al), tracking.NewBangumi(bgm)}
}
