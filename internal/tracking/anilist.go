package tracking

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MERURUXD/shiki/internal/model"
)

// AniListConfig points the AniList client at its endpoints.
type AniListConfig struct {
	// ClientID of Shiki's app on AniList; empty leaves only pasted tokens.
	ClientID string
	APIURL   string // GraphQL endpoint
	AuthURL  string // OAuth authorize endpoint
	SiteURL  string // for entry links
	UA       string
	HTTP     *http.Client
}

// AniList's own endpoints.
func AniListEndpoints() AniListConfig {
	return AniListConfig{
		APIURL:  "https://graphql.anilist.co/",
		AuthURL: "https://anilist.co/api/v2/oauth/authorize",
		SiteURL: "https://anilist.co",
	}
}

// AniList list statuses, as Mihon numbers them.
const (
	alReading   = 1
	alCompleted = 2
	alOnHold    = 3
	alDropped   = 4
	alPlanned   = 5
	alRereading = 6
)

var alStatuses = map[int]string{
	alReading: "CURRENT", alCompleted: "COMPLETED", alOnHold: "PAUSED",
	alDropped: "DROPPED", alPlanned: "PLANNING", alRereading: "REPEATING",
}

type aniList struct{ c AniListConfig }

func NewAniList(c AniListConfig) Tracker {
	if c.HTTP == nil {
		c.HTTP = HTTPClient()
	}
	return &aniList{c}
}

func (a *aniList) Info() Info {
	return Info{
		ID:   model.TrackerAniList,
		Name: "AniList",
		Statuses: []Status{{alReading, "Reading"}, {alCompleted, "Completed"}, {alOnHold, "On hold"},
			{alDropped, "Dropped"}, {alPlanned, "Plan to read"}, {alRereading, "Rereading"}},
		Reading: alReading, Completed: alCompleted, Rereading: alRereading, Planned: alPlanned,
		ReadingDates: true, Private: true, Delete: true,
	}
}

func (a *aniList) AuthURL(_ model.UserID) string {
	if a.c.ClientID == "" {
		return ""
	}
	return a.c.AuthURL + "?" + url.Values{"client_id": {a.c.ClientID}, "response_type": {"token"}}.Encode()
}

// gql runs one GraphQL request; AniList reports a bad token as a 400 with
// "Invalid token", which counts as expired. A GraphQL error fails the
// request even in a 200 reply, whose data is then null or partial.
func (a *aniList) gql(ctx context.Context, token, query string, vars map[string]any, out any) error {
	var reply struct {
		Data   json.RawMessage   `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	err := call(ctx, a.c.HTTP, "AniList", a.c.UA, http.MethodPost, a.c.APIURL, token, "application/json",
		jsonBody(map[string]any{"query": query, "variables": vars}), &reply)
	var e *Error
	if errors.As(err, &e) && token != "" && bytes.Contains(e.body, []byte("Invalid token")) {
		return fmt.Errorf("AniList: %w", ErrExpired)
	}
	if err != nil {
		return err
	}
	if len(reply.Errors) > 0 {
		return &Error{Tracker: "AniList", Msg: "request refused"}
	}
	if bytes.Equal(reply.Data, []byte("null")) || json.Unmarshal(reply.Data, out) != nil {
		return &Error{Tracker: "AniList", Msg: "unexpected reply"}
	}
	return nil
}

func (a *aniList) LoginCallback(ctx context.Context, _ model.UserID, callbackURL string) (model.TrackerLogin, error) {
	u, err := url.Parse(callbackURL)
	if err != nil {
		return model.TrackerLogin{}, fmt.Errorf("%w: bad callback URL", model.ErrInvalid)
	}
	// The implicit grant puts the token in the fragment.
	token := ""
	for _, raw := range []string{u.Fragment, u.RawQuery} {
		if v, err := url.ParseQuery(raw); err == nil && v.Get("access_token") != "" {
			token = v.Get("access_token")
			break
		}
	}
	if token == "" {
		return model.TrackerLogin{}, fmt.Errorf("%w: the callback URL carries no access token", model.ErrInvalid)
	}
	return a.LoginToken(ctx, token)
}

func (a *aniList) LoginToken(ctx context.Context, token string) (model.TrackerLogin, error) {
	var v struct {
		Viewer struct {
			ID               int64  `json:"id"`
			Name             string `json:"name"`
			MediaListOptions struct {
				ScoreFormat string `json:"scoreFormat"`
			} `json:"mediaListOptions"`
		} `json:"Viewer"`
	}
	if err := a.gql(ctx, token, `query { Viewer { id name mediaListOptions { scoreFormat } } }`, nil, &v); err != nil {
		return model.TrackerLogin{}, err
	}
	if v.Viewer.ID == 0 {
		return model.TrackerLogin{}, &Error{Tracker: "AniList", Msg: "no user behind the token"}
	}
	return model.TrackerLogin{
		RemoteUser:  strconv.FormatInt(v.Viewer.ID, 10),
		Username:    v.Viewer.Name,
		AccessToken: token,
		ExpiresAt:   jwtExpiry(token, time.Now().AddDate(1, 0, 0)),
		ScoreFormat: v.Viewer.MediaListOptions.ScoreFormat,
	}, nil
}

// jwtExpiry reads the exp claim of a JWT without checking it; AniList's
// tokens last a year, which is the fallback.
func jwtExpiry(token string, fallback time.Time) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return fallback
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return fallback
	}
	var c struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Exp <= 0 {
		return fallback
	}
	return time.Unix(c.Exp, 0).UTC()
}

// AniList tokens cannot be renewed.
func (a *aniList) Renew(context.Context, model.TrackerLogin) (model.TrackerLogin, bool, error) {
	return model.TrackerLogin{}, false, nil
}

// Scores are stored on AniList's 100-point scale whatever the user's
// format, as Mihon does; the list and display follow the format.
func (a *aniList) Scores(format string) []string {
	var out []string
	switch format {
	case "POINT_100":
		for i := 0; i <= 100; i++ {
			out = append(out, strconv.Itoa(i))
		}
	case "POINT_10_DECIMAL":
		for i := 0; i <= 100; i++ {
			out = append(out, strconv.FormatFloat(float64(i)/10, 'f', 1, 64))
		}
	case "POINT_5":
		for i := 0; i <= 5; i++ {
			out = append(out, strconv.Itoa(i)+" ★")
		}
	case "POINT_3":
		out = []string{"-", "😦", "😐", "😊"}
	default: // POINT_10, and before the format is known
		for i := 0; i <= 10; i++ {
			out = append(out, strconv.Itoa(i))
		}
	}
	return out
}

func (a *aniList) Score(format, display string) (float64, bool) {
	i := indexOf(a.Scores(format), display)
	if i < 0 {
		return 0, false
	}
	switch format {
	case "POINT_100", "POINT_10_DECIMAL":
		return float64(i), true
	case "POINT_5":
		if i == 0 {
			return 0, true
		}
		return float64(i*20 - 10), true
	case "POINT_3":
		if i == 0 {
			return 0, true
		}
		return float64(i*25 + 10), true
	default:
		return float64(i * 10), true
	}
}

func (a *aniList) DisplayScore(format string, score float64) string {
	switch format {
	case "POINT_100":
		return strconv.Itoa(int(score))
	case "POINT_10_DECIMAL":
		return strconv.FormatFloat(float64(int(score))/10, 'f', 1, 64)
	case "POINT_5":
		if score == 0 {
			return "0 ★"
		}
		return strconv.Itoa(int((score+10)/20)) + " ★"
	case "POINT_3":
		switch {
		case score == 0:
			return "-"
		case score <= 35:
			return "😦"
		case score <= 60:
			return "😐"
		}
		return "😊"
	default:
		return strconv.Itoa(int(score) / 10)
	}
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

const alMediaFields = `id title { userPreferred } coverImage { large } format status chapters description
	startDate { year month day } averageScore siteUrl`

type alMedia struct {
	ID    int64 `json:"id"`
	Title struct {
		UserPreferred string `json:"userPreferred"`
	} `json:"title"`
	CoverImage struct {
		Large string `json:"large"`
	} `json:"coverImage"`
	Format       string      `json:"format"`
	Status       string      `json:"status"`
	Chapters     int         `json:"chapters"`
	Description  string      `json:"description"`
	StartDate    alFuzzyDate `json:"startDate"`
	AverageScore *float64    `json:"averageScore"`
	SiteURL      string      `json:"siteUrl"`
}

type alFuzzyDate struct {
	Year  *int `json:"year"`
	Month *int `json:"month"`
	Day   *int `json:"day"`
}

// time reads a full date as a day; partial dates are unknown.
func (d alFuzzyDate) time() time.Time {
	if d.Year == nil || d.Month == nil || d.Day == nil {
		return time.Time{}
	}
	return time.Date(*d.Year, time.Month(*d.Month), *d.Day, 0, 0, 0, 0, time.UTC)
}

func alDate(t time.Time) map[string]any {
	if t.IsZero() {
		return map[string]any{"year": nil, "month": nil, "day": nil}
	}
	t = t.UTC()
	return map[string]any{"year": t.Year(), "month": int(t.Month()), "day": t.Day()}
}

func (a *aniList) mangaURL(id int64) string {
	return a.c.SiteURL + "/manga/" + strconv.FormatInt(id, 10)
}

func (a *aniList) result(m alMedia) SearchResult {
	r := SearchResult{
		RemoteID:         m.ID,
		Title:            m.Title.UserPreferred,
		CoverURL:         m.CoverImage.Large,
		Summary:          cleanText(m.Description, 4000),
		PublishingStatus: m.Status,
		PublishingType:   strings.ReplaceAll(m.Format, "_", "-"),
		URL:              a.mangaURL(m.ID),
		TotalChapters:    m.Chapters,
		Score:            -1,
	}
	if m.AverageScore != nil {
		r.Score = *m.AverageScore
	}
	if t := m.StartDate.time(); !t.IsZero() {
		r.StartDate = t.Format(time.DateOnly)
	}
	return r
}

func (a *aniList) Search(ctx context.Context, token, query string) ([]SearchResult, error) {
	if id, ok := strings.CutPrefix(query, "id:"); ok {
		if n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64); err == nil {
			m, err := a.media(ctx, token, n)
			if isNotFound(err) {
				return []SearchResult{}, nil
			}
			if err != nil {
				return nil, err
			}
			return []SearchResult{a.result(m)}, nil
		}
	}
	var v struct {
		Page struct {
			Media []alMedia `json:"media"`
		} `json:"Page"`
	}
	err := a.gql(ctx, token, `query Search($query: String) {
		Page(perPage: 50) { media(search: $query, type: MANGA, format_not_in: [NOVEL]) { `+alMediaFields+` } } }`,
		map[string]any{"query": query}, &v)
	if err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(v.Page.Media))
	for _, m := range v.Page.Media {
		out = append(out, a.result(m))
	}
	return out, nil
}

func (a *aniList) media(ctx context.Context, token string, id int64) (alMedia, error) {
	var v struct {
		Media *alMedia `json:"Media"`
	}
	err := a.gql(ctx, token, `query ($id: Int) { Media(id: $id, type: MANGA) { `+alMediaFields+` } }`,
		map[string]any{"id": id}, &v)
	if err == nil && v.Media == nil {
		err = &Error{Tracker: "AniList", Status: http.StatusNotFound, Msg: "not found"}
	}
	if err != nil {
		return alMedia{}, err
	}
	return *v.Media, nil
}

func (a *aniList) Subject(ctx context.Context, token string, remoteID int64) (model.Track, error) {
	m, err := a.media(ctx, token, remoteID)
	if err != nil {
		return model.Track{}, err
	}
	return model.Track{Tracker: model.TrackerAniList, RemoteID: m.ID, Title: m.Title.UserPreferred,
		URL: a.mangaURL(m.ID), TotalChapters: m.Chapters}, nil
}

func (a *aniList) Find(ctx context.Context, s Session, remoteID int64) (model.Track, bool, error) {
	user, err := strconv.ParseInt(s.RemoteUser, 10, 64)
	if err != nil {
		return model.Track{}, false, &Error{Tracker: "AniList", Msg: "bad stored user id"}
	}
	var v struct {
		Page struct {
			MediaList []struct {
				ID          int64       `json:"id"`
				Status      string      `json:"status"`
				ScoreRaw    float64     `json:"scoreRaw"`
				Progress    int         `json:"progress"`
				Private     bool        `json:"private"`
				StartedAt   alFuzzyDate `json:"startedAt"`
				CompletedAt alFuzzyDate `json:"completedAt"`
				Media       alMedia     `json:"media"`
			} `json:"mediaList"`
		} `json:"Page"`
	}
	err = a.gql(ctx, s.Token, `query ($id: Int!, $manga_id: Int!) { Page { mediaList(userId: $id, type: MANGA, mediaId: $manga_id) {
		id status scoreRaw: score(format: POINT_100) progress private
		startedAt { year month day } completedAt { year month day } media { `+alMediaFields+` } } } }`,
		map[string]any{"id": user, "manga_id": remoteID}, &v)
	if err != nil || len(v.Page.MediaList) == 0 {
		return model.Track{}, false, err
	}
	e := v.Page.MediaList[0]
	status := alReading
	for k, name := range alStatuses {
		if name == e.Status {
			status = k
		}
	}
	return model.Track{
		Tracker:         model.TrackerAniList,
		RemoteID:        e.Media.ID,
		LibraryID:       e.ID,
		Title:           e.Media.Title.UserPreferred,
		URL:             a.mangaURL(e.Media.ID),
		Status:          status,
		LastChapterRead: float64(e.Progress),
		TotalChapters:   e.Media.Chapters,
		Score:           e.ScoreRaw,
		StartedAt:       e.StartedAt.time(),
		FinishedAt:      e.CompletedAt.time(),
		Private:         e.Private,
	}, true, nil
}

func (a *aniList) status(t model.Track) (string, error) {
	s, ok := alStatuses[t.Status]
	if !ok {
		return "", fmt.Errorf("%w: no AniList status %d", model.ErrInvalid, t.Status)
	}
	return s, nil
}

type alSaveReply struct {
	SaveMediaListEntry struct {
		ID int64 `json:"id"`
	} `json:"SaveMediaListEntry"`
}

func (a *aniList) Add(ctx context.Context, s Session, t model.Track) (model.Track, error) {
	status, err := a.status(t)
	if err != nil {
		return t, err
	}
	var v alSaveReply
	err = a.gql(ctx, s.Token, `mutation ($mangaId: Int, $progress: Int, $status: MediaListStatus, $private: Boolean,
		$score: Int, $startedAt: FuzzyDateInput, $completedAt: FuzzyDateInput) {
		SaveMediaListEntry(mediaId: $mangaId, progress: $progress, status: $status, private: $private,
			scoreRaw: $score, startedAt: $startedAt, completedAt: $completedAt) { id } }`,
		map[string]any{"mangaId": t.RemoteID, "progress": int(t.LastChapterRead), "status": status, "private": t.Private,
			"score": int(t.Score), "startedAt": alDate(t.StartedAt), "completedAt": alDate(t.FinishedAt)}, &v)
	if err != nil {
		return t, err
	}
	if v.SaveMediaListEntry.ID <= 0 {
		return t, &Error{Tracker: "AniList", Msg: "save not confirmed"}
	}
	t.LibraryID = v.SaveMediaListEntry.ID
	return t, nil
}

func (a *aniList) Update(ctx context.Context, s Session, t model.Track) (model.Track, error) {
	if t.LibraryID == 0 {
		// Records from old backups lack the list entry id.
		remote, found, err := a.Find(ctx, s, t.RemoteID)
		if err != nil {
			return t, err
		}
		if !found {
			return a.Add(ctx, s, t)
		}
		t.LibraryID = remote.LibraryID
	}
	status, err := a.status(t)
	if err != nil {
		return t, err
	}
	var v alSaveReply
	err = a.gql(ctx, s.Token, `mutation ($listId: Int, $progress: Int, $status: MediaListStatus, $private: Boolean,
		$score: Int, $startedAt: FuzzyDateInput, $completedAt: FuzzyDateInput) {
		SaveMediaListEntry(id: $listId, progress: $progress, status: $status, private: $private,
			scoreRaw: $score, startedAt: $startedAt, completedAt: $completedAt) { id } }`,
		map[string]any{"listId": t.LibraryID, "progress": int(t.LastChapterRead), "status": status, "private": t.Private,
			"score": int(t.Score), "startedAt": alDate(t.StartedAt), "completedAt": alDate(t.FinishedAt)}, &v)
	if err != nil {
		return t, err
	}
	if v.SaveMediaListEntry.ID != t.LibraryID {
		return t, &Error{Tracker: "AniList", Msg: "save not confirmed"}
	}
	return t, nil
}

func (a *aniList) Delete(ctx context.Context, s Session, t model.Track) error {
	if t.LibraryID == 0 {
		remote, found, err := a.Find(ctx, s, t.RemoteID)
		if err != nil || !found {
			return err
		}
		t.LibraryID = remote.LibraryID
	}
	var v struct {
		DeleteMediaListEntry struct {
			Deleted bool `json:"deleted"`
		} `json:"DeleteMediaListEntry"`
	}
	if err := a.gql(ctx, s.Token, `mutation ($listId: Int) { DeleteMediaListEntry(id: $listId) { deleted } }`,
		map[string]any{"listId": t.LibraryID}, &v); err != nil {
		return err
	}
	if !v.DeleteMediaListEntry.Deleted {
		return &Error{Tracker: "AniList", Msg: "deletion not confirmed"}
	}
	return nil
}
