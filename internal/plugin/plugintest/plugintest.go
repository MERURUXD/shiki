// Package plugintest builds and fakes plugins for Shiki's tests.
package plugintest

import (
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

var (
	mu    sync.Mutex
	built = map[string][]byte{}
)

// Fiction returns the bundled test plugin (testdata/fiction) built with the
// given link-time variables of its main package: pluginID, version,
// sourceKey, mihonIDs (comma-separated), mangaPrefix, chapterPrefix, api.
func Fiction(t testing.TB, vars map[string]string) []byte {
	_, file, _, _ := runtime.Caller(0)
	return Build(t, filepath.Join(filepath.Dir(file), "testdata", "fiction"), vars)
}

// Build compiles the plugin main package in dir to a wasip1 module, with
// the module proxy off so tests never reach the network. Results are cached
// for the life of the test binary.
func Build(t testing.TB, dir string, vars map[string]string) []byte {
	t.Helper()
	var ld []string
	for _, k := range slices.Sorted(maps.Keys(vars)) {
		ld = append(ld, "-X main."+k+"="+vars[k])
	}
	key := dir + "\x00" + strings.Join(ld, " ")
	mu.Lock()
	defer mu.Unlock()
	if b, ok := built[key]; ok {
		return b
	}
	out := filepath.Join(t.TempDir(), "plugin.wasm")
	goTool := "go"
	if root := runtime.GOROOT(); root != "" {
		goTool = filepath.Join(root, "bin", goTool)
		if runtime.GOOS == "windows" {
			goTool += ".exe"
		}
	}
	cmd := exec.Command(goTool, "build", "-buildmode=c-shared", "-trimpath", "-ldflags=-s "+strings.Join(ld, " "), "-o", out, ".")
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GOOS=wasip1", "GOARCH=wasm", "CGO_ENABLED=0", "GOPROXY=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=mod", "GOWORK=off")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("build plugin %s: %v\n%s", dir, err, stderr.String())
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	built[key] = b
	return b
}

// Site serves h as every host a plugin contacts: the transport it returns
// sends all requests to one httptest server, whatever their URL's host.
func Site(t testing.TB, h http.Handler) http.RoundTripper {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return rewrite{srv: srv}
}

type rewrite struct{ srv *httptest.Server }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.URL.Scheme = "http"
	out.URL.Host = r.srv.Listener.Addr().String()
	out.Host = req.URL.Host
	resp, err := r.srv.Client().Transport.RoundTrip(out)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}
