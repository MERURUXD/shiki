package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/MERURUXD/shiki/api"
)

// TestAbsentTimesAreNull: an optional time the server has no value for is
// sent as null, as the package documents, not left out.
func TestAbsentTimesAreNull(t *testing.T) {
	b, err := json.Marshal(api.Job{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"finishedAt":null`) {
		t.Fatalf("running job = %s", b)
	}
}
