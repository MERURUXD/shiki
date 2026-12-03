package main

import (
	"path/filepath"
	"testing"
)

func TestThirdPartyLicensesUpToDate(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	text, err := render(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := upToDate(filepath.Join(root, output), text); err != nil {
		t.Fatal(err)
	}
}
