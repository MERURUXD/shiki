package shiki

import (
	"net/http"

	"github.com/MERURUXD/shiki/internal/tracking"
)

// Shiki's apps on the trackers. A client app cannot keep a secret, so the
// Bangumi one sits here in the open, as Suwayomi's does; it only names the
// app, and every login still needs the user's own consent on Bangumi.
// The redirects are the ones registered with the apps: AniList shows the
// token on its own page for the user to paste, and Bangumi and MyAnimeList
// send the code to a listener the client runs on these addresses.
// MyAnimeList's app is a public client without a secret.
const (
	aniListClientID = "58554"
	bangumiClientID = "bgm77566b0d509e77ff4"
	bangumiSecret   = "1c96f6b55eef729871259f18d365bbd2"
	bangumiRedirect = "http://127.0.0.1:4581/tracker/bangumi"
	malClientID     = "dd018011e3c79e06a780b3057d375973"
	malRedirect     = "http://127.0.0.1:4581/tracker/myanimelist"
)

// trackers are the real trackers. Tests build their own against local
// stand-ins (package trackingtest), so nothing here is reached from tests.
func trackers(hc *http.Client) []tracking.Tracker {
	// Bangumi asks API users for a User-Agent of developer ID, app name and,
	// for distributed apps, version, followed by the homepage.
	ua := "MERURUXD/shiki/" + Version + " (https://github.com/MERURUXD/shiki)"
	al := tracking.AniListEndpoints()
	al.ClientID, al.UA, al.HTTP = aniListClientID, ua, hc
	bgm := tracking.BangumiEndpoints()
	bgm.ClientID, bgm.Secret, bgm.RedirectURL, bgm.UA, bgm.HTTP = bangumiClientID, bangumiSecret, bangumiRedirect, ua, hc
	mal := tracking.MyAnimeListEndpoints()
	mal.ClientID, mal.RedirectURL, mal.UA, mal.HTTP = malClientID, malRedirect, ua, hc
	return []tracking.Tracker{tracking.NewAniList(al), tracking.NewBangumi(bgm), tracking.NewMyAnimeList(mal)}
}
