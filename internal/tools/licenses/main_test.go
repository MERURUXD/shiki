package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGoLicense(t *testing.T) {
	prefix := t.TempDir()
	goroot := filepath.Join(prefix, "libexec")
	if err := os.Mkdir(goroot, 0o755); err != nil {
		t.Fatal(err)
	}
	expect := func(want string) {
		t.Helper()
		got, err := goLicense(goroot)
		if want == "" && err == nil {
			t.Fatalf("goLicense = %q, want an error", got)
		}
		if want != "" && (err != nil || got != want) {
			t.Fatalf("goLicense = %q, %v, want %q", got, err, want)
		}
	}
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("license"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	expect("")
	above := filepath.Join(prefix, "LICENSE")
	write(above)
	expect(above)
	inside := filepath.Join(goroot, "LICENSE")
	write(inside)
	expect(inside)
}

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
