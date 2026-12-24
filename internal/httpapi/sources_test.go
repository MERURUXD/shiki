package httpapi

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/MERURUXD/shiki/api"
	"github.com/MERURUXD/shiki/internal/chapteralias"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/store"
)

func TestListSourcesExcludesMihonImportAliases(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	admin := e.setupAdmin()

	manifest, err := json.Marshal(plugin.Manifest{
		ABI:     1,
		ID:      "fiction-alias",
		Version: "1.0.0",
		Sources: []plugin.SourceInfo{{
			Key:      "fiction-site",
			Name:     "虚构站点",
			Lang:     "zh",
			MihonIDs: []int64{200001, 200002},
			MihonImportAliases: []plugin.MihonImportAlias{{
				ID:             100001,
				ChapterURLRule: chapteralias.ComicUUIDPath,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.InstallPlugin(t.Context(), store.PluginRecord{
		ID:       "fiction-alias",
		Version:  "1.0.0",
		SHA256:   "0000000000000000000000000000000000000000000000000000000000000000",
		Manifest: manifest,
	}, []store.PluginSource{{
		Key:      "fiction-site",
		Name:     "虚构站点",
		Lang:     "zh",
		MihonIDs: []int64{200001, 200002},
		MihonImportAliases: []store.MihonImportAlias{{
			ID:             100001,
			ChapterURLRule: chapteralias.ComicUUIDPath,
		}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.ResolveMihonSource(t.Context(), 300001, "虚构外来源"); err != nil {
		t.Fatal(err)
	}

	var gotSources []api.Source
	e.want(200, "GET", "/api/v1/sources", admin.AccessToken, nil, &gotSources)
	var gotPlugins []api.Plugin
	e.want(200, "GET", "/api/v1/plugins", admin.AccessToken, nil, &gotPlugins)

	var pluginSourceMihonIDs []string
	for _, p := range gotPlugins {
		if p.ID != "fiction-alias" {
			continue
		}
		for _, s := range p.Sources {
			if s.Key == "fiction-site" {
				pluginSourceMihonIDs = s.MihonIDs
			}
		}
	}
	wantCanonical := []string{"200001", "200002"}
	if !slices.Equal(pluginSourceMihonIDs, wantCanonical) {
		t.Fatalf("GET /api/v1/plugins fiction-site mihonIds = %v, want %v", pluginSourceMihonIDs, wantCanonical)
	}

	var foundPluginSource, foundForeignSource bool
	for _, s := range gotSources {
		switch s.Key {
		case "fiction-site":
			foundPluginSource = true
			if !slices.Equal(s.MihonIDs, pluginSourceMihonIDs) {
				t.Fatalf("GET /api/v1/sources fiction-site mihonIds = %v, want %v (matching GET /api/v1/plugins)", s.MihonIDs, pluginSourceMihonIDs)
			}
		case "mihon:300001":
			foundForeignSource = true
			wantForeign := []string{"300001"}
			if !slices.Equal(s.MihonIDs, wantForeign) {
				t.Fatalf("GET /api/v1/sources foreign mihonIds = %v, want %v", s.MihonIDs, wantForeign)
			}
		}
	}
	if !foundPluginSource {
		t.Fatal("GET /api/v1/sources missing fiction-site")
	}
	if !foundForeignSource {
		t.Fatal("GET /api/v1/sources missing foreign source mihon:300001")
	}
}
