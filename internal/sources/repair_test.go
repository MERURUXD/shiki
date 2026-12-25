package sources_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/MERURUXD/shiki/internal/model"
	"github.com/MERURUXD/shiki/internal/plugin"
	"github.com/MERURUXD/shiki/internal/plugin/plugintest"
	serverbackup "github.com/MERURUXD/shiki/internal/snapshot"
	"github.com/MERURUXD/shiki/internal/sources"
)

var moduleDamage = map[string]func(t *testing.T, file string){
	"missing": func(t *testing.T, file string) {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	},
	"empty": func(t *testing.T, file string) {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	},
	"altered": func(t *testing.T, file string) {
		if err := os.WriteFile(file, []byte("fictional damage"), 0o600); err != nil {
			t.Fatal(err)
		}
	},
}

// TestReinstallRepairsDamagedModule: installing the registered module again
// puts a damaged file back, with the plugin's registration left as it was,
// and full server backups work again.
func TestReinstallRepairsDamagedModule(t *testing.T) {
	t.Parallel()
	installs := map[string]func(e *env, m *sources.Manager, repo int64, wasm []byte) (sources.Installed, error){
		"install": func(e *env, m *sources.Manager, repo int64, _ []byte) (sources.Installed, error) {
			return m.InstallFromRepo(e.ctx, repo, "fiction")
		},
		"update": func(e *env, m *sources.Manager, _ int64, _ []byte) (sources.Installed, error) {
			return m.UpdatePlugin(e.ctx, "fiction")
		},
		"file": func(e *env, m *sources.Manager, _ int64, wasm []byte) (sources.Installed, error) {
			return m.InstallFile(e.ctx, wasm)
		},
	}
	for how, install := range installs {
		for damage, apply := range moduleDamage {
			t.Run(how+"/"+damage, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t)
				r := newRepo(t)
				wasm := plugintest.Fiction(t, nil)
				r.publish(e.rt, wasm)
				repo, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); err != nil {
					t.Fatal(err)
				}
				before, err := e.db.Plugin(e.ctx, "fiction")
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(e.dir, plugin.ModuleFilename("fiction", sha(wasm)))
				apply(t, file)

				m := e.manager(t) // a restart: nothing loaded yet
				src := e.sourceID(t, "fiction")
				popular := sources.BrowseRequest{Listing: sources.Popular, Page: 1}
				if _, _, err := m.Browse(e.ctx, src, popular); !errors.Is(err, model.ErrUnavailable) {
					t.Fatalf("browse with a damaged module = %v, want unavailable", err)
				}
				backup := serverbackup.Source{DB: e.db, PluginDir: e.dir, Version: "test", PinPluginFiles: m.PinPluginFiles}
				if _, err := serverbackup.Write(e.ctx, backup, filepath.Join(t.TempDir(), "damaged.zip")); err == nil {
					t.Fatal("backup succeeded with a damaged module")
				}

				inst, err := install(e, m, repo.ID, wasm)
				if err != nil {
					t.Fatalf("repair: %v", err)
				}
				if inst.Manifest.ID != "fiction" || inst.Record.SHA256 != before.SHA256 {
					t.Errorf("repair reported %+v", inst)
				}
				if got, err := os.ReadFile(file); err != nil || sha(got) != sha(wasm) {
					t.Errorf("module after repair: %v", err)
				}
				after, err := e.db.Plugin(e.ctx, "fiction")
				if err != nil {
					t.Fatal(err)
				}
				if after.RepoID != before.RepoID || after.Version != before.Version || after.SHA256 != before.SHA256 || !after.UpdatedAt.Equal(before.UpdatedAt) {
					t.Errorf("registration changed by repair: %+v, was %+v", after, before)
				}
				if _, _, err := m.Browse(e.ctx, src, popular); err != nil {
					t.Errorf("browse after repair: %v", err)
				}
				if _, err := serverbackup.Write(e.ctx, backup, filepath.Join(t.TempDir(), "repaired.zip")); err != nil {
					t.Errorf("backup after repair: %v", err)
				}
				// Nothing left to repair: the version is simply installed.
				if _, err := install(e, m, repo.ID, wasm); !errors.Is(err, model.ErrConflict) {
					t.Errorf("reinstall over an intact module = %v, want conflict", err)
				}
			})
		}
	}
}

// TestDamagedModuleTakesOnlyItsOwnBytes: a damaged file does not open the way
// to an older version or to another build of the same version.
func TestDamagedModuleTakesOnlyItsOwnBytes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := newRepo(t)
	wasm := plugintest.Fiction(t, map[string]string{"version": "1.1.0"})
	r.publish(e.rt, wasm)
	repo, _, err := e.m.AddRepo(e.ctx, r.url(), r.pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(e.dir, plugin.ModuleFilename("fiction", sha(wasm)))
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for name, other := range map[string][]byte{
		"older version":              plugintest.Fiction(t, nil),
		"other build of the version": plugintest.Fiction(t, map[string]string{"version": "1.1.0", "contentRating": "adult"}),
	} {
		if sha(other) == sha(wasm) {
			t.Fatalf("%s has the installed module's bytes", name)
		}
		r.publish(e.rt, other)
		if _, err := e.m.InstallFromRepo(e.ctx, repo.ID, "fiction"); !errors.Is(err, model.ErrConflict) {
			t.Errorf("%s from the repository = %v, want conflict", name, err)
		}
		if _, err := e.m.InstallFile(e.ctx, other); !errors.Is(err, model.ErrConflict) {
			t.Errorf("%s from a file = %v, want conflict", name, err)
		}
	}
	if mods, _ := filepath.Glob(filepath.Join(e.dir, "*.wasm")); len(mods) != 0 {
		t.Errorf("refused installs left modules: %v", mods)
	}
}
