// Command licenses writes THIRD_PARTY_LICENSES.txt: the license and notice
// files of every module, and of the Go standard library, compiled into the
// shiki and shiki-repo binaries on the platforms Shiki ships for.
//
//	go run ./internal/tools/licenses         # rewrite the file
//	go run ./internal/tools/licenses -check  # fail if it is stale
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/MERURUXD/shiki/internal/fsutil"
)

const output = "THIRD_PARTY_LICENSES.txt"

var (
	commands  = []string{"./cmd/shiki", "./cmd/shiki-repo"}
	platforms = []string{"linux/amd64", "linux/arm64", "windows/amd64", "darwin/arm64"}
	// Directories carrying one of these files are collected as a whole, so
	// a module's NOTICE travels with its LICENSE.
	licenseFile = regexp.MustCompile(`(?i)^(LICEN[CS]E|COPYING|NOTICE|PATENTS|COPYRIGHT)(\.|$)`)
)

func main() {
	check := flag.Bool("check", false, "fail if "+output+" is stale instead of rewriting it")
	flag.Parse()
	root, err := moduleRoot()
	if err != nil {
		fail(err)
	}
	text, err := render(root)
	if err != nil {
		fail(err)
	}
	path := filepath.Join(root, output)
	if *check {
		if err := upToDate(path, text); err != nil {
			fail(err)
		}
		return
	}
	if err := fsutil.WriteFileAtomic(path, []byte(text), 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "licenses:", err)
	os.Exit(1)
}

func upToDate(path, want string) error {
	got, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// A Windows checkout may have converted the line endings.
	if strings.ReplaceAll(string(got), "\r\n", "\n") != want {
		return fmt.Errorf("%s is stale; run go run ./internal/tools/licenses", output)
	}
	return nil
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOMOD: %w", err)
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == os.DevNull {
		return "", fmt.Errorf("not inside a module")
	}
	return filepath.Dir(mod), nil
}

// goLicense finds the Go distribution's license. Homebrew keeps it one level
// above GOROOT, next to the libexec directory that is GOROOT.
func goLicense(goroot string) (string, error) {
	for _, dir := range []string{goroot, filepath.Dir(goroot)} {
		path := filepath.Join(dir, "LICENSE")
		_, err := os.Stat(path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("no Go license in or above %s", goroot)
}

// component is one licensed body of code: a module at a version, or the Go
// distribution. files maps a path relative to its root to the file on disk.
type component struct {
	files map[string]string
}

func render(root string) (string, error) {
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOROOT: %w", err)
	}
	gorootDir := filepath.Clean(strings.TrimSpace(string(goroot)))
	vendor := filepath.Join(gorootDir, "src", "vendor")

	comps := map[string]*component{}
	seen := map[string]bool{}
	add := func(name, dir, base string) error {
		c := comps[name]
		if c == nil {
			c = &component{files: map[string]string{}}
			comps[name] = c
		}
		if seen[dir] {
			return nil
		}
		seen[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Type().IsRegular() && licenseFile.MatchString(e.Name()) {
				rel, err := filepath.Rel(base, filepath.Join(dir, e.Name()))
				if err != nil {
					return err
				}
				c.files[filepath.ToSlash(rel)] = filepath.Join(dir, e.Name())
			}
		}
		return nil
	}
	dict := filepath.Join(root, "internal", "hanzi", "opencc")
	if err := add("OpenCC (dictionary data)", dict, dict); err != nil {
		return "", err
	}
	// walk collects dir and its parents up to and including boundary.
	walk := func(name, dir, boundary, base string) error {
		for {
			rel, err := filepath.Rel(boundary, dir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return nil
			}
			if err := add(name, dir, base); err != nil {
				return err
			}
			if rel == "." {
				return nil
			}
			dir = filepath.Dir(dir)
		}
	}

	// The Go distribution is named without its version: its license does
	// not change between releases, and builds use whatever Go is installed.
	const goName = "Go"
	if err := add(goName, gorootDir, gorootDir); err != nil {
		return "", err
	}
	license, err := goLicense(gorootDir)
	if err != nil {
		return "", err
	}
	comps[goName].files["LICENSE"] = license
	for _, platform := range platforms {
		goos, goarch, _ := strings.Cut(platform, "/")
		args := append([]string{"list", "-deps", "-mod=readonly",
			"-f", "{{.ImportPath}}|{{.Dir}}{{with .Module}}{{if not .Main}}|{{.Path}} {{.Version}}|{{.Dir}}{{end}}{{end}}"}, commands...)
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("go list for %s: %v: %s", platform, err, stderr.String())
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			fields := strings.Split(line, "|")
			importPath, dir := fields[0], fields[1]
			switch {
			case len(fields) == 4:
				if err := walk(fields[2], dir, fields[3], fields[3]); err != nil {
					return "", err
				}
			case strings.HasPrefix(importPath, "vendor/"):
				if err := walk(goName, dir, vendor, gorootDir); err != nil {
					return "", err
				}
			}
		}
	}

	names := make([]string, 0, len(comps))
	for name := range comps {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("Shiki - third-party licenses\n")
	b.WriteString("Generated by internal/tools/licenses. Do not edit.\n")
	for _, name := range names {
		c := comps[name]
		if len(c.files) == 0 {
			return "", fmt.Errorf("no license found for %s", name)
		}
		fmt.Fprintf(&b, "\n===== %s =====\n", name)
		rels := make([]string, 0, len(c.files))
		for rel := range c.files {
			rels = append(rels, rel)
		}
		sort.Strings(rels)
		for _, rel := range rels {
			data, err := os.ReadFile(c.files[rel])
			if err != nil {
				return "", err
			}
			text := strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
			fmt.Fprintf(&b, "\n--- %s ---\n%s\n", rel, text)
		}
	}
	return b.String(), nil
}
