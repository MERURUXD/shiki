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

func TestCategoryPatchShelfPolicyTristateJSON(t *testing.T) {
	omitted, err := json.Marshal(api.CategoryPatch{ShelfPolicy: nil})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(omitted), `"shelfPolicy"`) {
		t.Fatalf("nil ShelfPolicy should be omitted, got %s", omitted)
	}

	empty, err := json.Marshal(api.CategoryPatch{ShelfPolicy: map[string]bool{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(empty), `"shelfPolicy":{}`) {
		t.Fatalf("empty non-nil ShelfPolicy should marshal as {}, got %s", empty)
	}

	nonEmpty, err := json.Marshal(api.CategoryPatch{ShelfPolicy: map[string]bool{"pinFirst": true}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nonEmpty), `"shelfPolicy":{"pinFirst":true}`) {
		t.Fatalf("non-empty ShelfPolicy = %s", nonEmpty)
	}

	var pOmitted api.CategoryPatch
	if err := json.Unmarshal([]byte(`{}`), &pOmitted); err != nil {
		t.Fatal(err)
	}
	if pOmitted.ShelfPolicy != nil {
		t.Fatalf("omitted shelfPolicy decoded to %#v, want nil", pOmitted.ShelfPolicy)
	}

	var pNull api.CategoryPatch
	if err := json.Unmarshal([]byte(`{"shelfPolicy":null}`), &pNull); err != nil {
		t.Fatal(err)
	}
	if pNull.ShelfPolicy != nil {
		t.Fatalf("null shelfPolicy decoded to %#v, want nil", pNull.ShelfPolicy)
	}

	var pEmpty api.CategoryPatch
	if err := json.Unmarshal([]byte(`{"shelfPolicy":{}}`), &pEmpty); err != nil {
		t.Fatal(err)
	}
	if pEmpty.ShelfPolicy == nil || len(pEmpty.ShelfPolicy) != 0 {
		t.Fatalf("empty shelfPolicy decoded to %#v, want non-nil empty map", pEmpty.ShelfPolicy)
	}
}
