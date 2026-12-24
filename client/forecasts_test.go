package client_test

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/client"
	"github.com/MERURUXD/shiki/internal/backup/mihon"
)

func TestUpdateForecastCalendar(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _ := newServer(t, true)
	c := client.NewInProcess(s.Handler())
	if info := must[api.ServerInfo](t)(c.Info(ctx)); info.APILevel < 18 {
		t.Fatal(info.APILevel)
	}
	if must[api.UserSettings](t)(c.Settings(ctx)).SmartUpdates {
		t.Fatal("smart checks defaulted on")
	}
	if !must[api.UserSettings](t)(c.UpdateSettings(ctx, api.UserSettingsPatch{SmartUpdates: new(true)})).SmartUpdates {
		t.Fatal("smart checks disabled")
	}
	last := time.Now().UTC().Truncate(time.Second).Add(-24 * time.Hour)
	m := mihon.Manga{Source: 42, Title: "Weekly", URL: "/weekly", Favorite: true}
	for i := range 5 {
		m.Chapters = append(m.Chapters, mihon.Chapter{URL: fmt.Sprintf("/%d", i), Name: fmt.Sprintf("第%d话", i+1), ChapterNumber: float32(i + 1), SourceOrder: int64(4 - i), DateUpload: last.AddDate(0, 0, -7*(4-i)).UnixMilli()})
	}
	var b bytes.Buffer
	if err := mihon.Encode(&b, &mihon.Backup{Sources: []mihon.Source{{Name: "Fiction", SourceID: 42}}, Manga: []mihon.Manga{m}}); err != nil {
		t.Fatal(err)
	}
	if job := waitJob(t, c, must[api.Job](t)(c.ImportBackup(ctx, b.Bytes()))); job.State != api.JobSucceeded {
		t.Fatal(job.State)
	}
	mid := must[api.Library](t)(c.Library(ctx)).Entries[0].Manga.ID
	fetch := func(q client.ForecastQuery) api.UpdateForecast {
		t.Helper()
		got := must[[]api.UpdateForecast](t)(c.UpdateForecasts(ctx, q))
		if len(got) != 1 || len(got[0].Predictions) != 1 {
			t.Fatalf("forecast = %+v", got)
		}
		return got[0]
	}
	detail := fetch(client.ForecastQuery{MangaID: mid})
	start := last.In(time.FixedZone("test", 9*3600))
	calendar := fetch(client.ForecastQuery{Since: start, Until: start.AddDate(0, 0, 8)})
	if len(calendar.History) != 1 || !calendar.History[0].At.Equal(last) || detail.Predictions[0].Start == nil || !reflect.DeepEqual(calendar.Predictions, detail.Predictions) {
		t.Fatalf("calendar %+v, detail %+v", calendar, detail)
	}
	if _, err := c.UpdateForecasts(ctx, client.ForecastQuery{}); !client.IsCode(err, api.CodeInvalid) {
		t.Fatalf("unbounded calendar: %v", err)
	}
}
