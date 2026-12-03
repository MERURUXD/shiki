package sdktest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MERURUXD/shiki/sdk"
)

func TestResponseURLAfterRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /start", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final?from=start", http.StatusFound)
	})
	mux.HandleFunc("GET /final", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for _, tc := range []struct {
		client *Client
		origin string
	}{
		{&Client{HTTP: srv.Client()}, srv.URL},
		{To(srv.URL), "https://fiction.test"},
	} {
		response, err := tc.client.Do(t.Context(), &sdk.Request{URL: tc.origin + "/start"})
		if err != nil || response.URL != tc.origin+"/final?from=start" {
			t.Fatalf("response from %s: %+v, %v", tc.origin, response, err)
		}
	}
}
