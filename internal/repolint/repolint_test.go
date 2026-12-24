package repolint

import (
	"bufio"
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/MERURUXD/shiki"

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatal(err)
	}
	return root
}

// ignoredAtRoot lists the root entries .gitignore anchors with a leading
// slash: build output, local data and files kept out of the repository.
func ignoredAtRoot(t *testing.T, root string) map[string]bool {
	t.Helper()
	f, err := os.Open(filepath.Join(root, ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ignored := map[string]bool{".git": true}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); strings.HasPrefix(line, "/") {
			ignored[strings.Trim(line, "/")] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return ignored
}

// walk calls fn for every file of the repository that is not ignored at
// the root, with its slash-separated path relative to root.
func walk(t *testing.T, root string, fn func(rel, path string)) {
	t.Helper()
	ignored := ignoredAtRoot(t, root)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel != "." && !strings.Contains(rel, "/") && ignored[rel] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			fn(rel, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// goFiles returns the non-test Go files of the server module and of sdk,
// outside testdata, parsed.
func goFiles(t *testing.T, root string) (*token.FileSet, map[string]*ast.File) {
	t.Helper()
	files := map[string]*ast.File{}
	fset := token.NewFileSet()
	walk(t, root, func(rel, path string) {
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") ||
			strings.Contains("/"+rel, "/testdata/") {
			return
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[rel] = f
	})
	if len(files) < 50 {
		t.Fatalf("found only %d Go files under %s", len(files), root)
	}
	return fset, files
}

func imports(f *ast.File) []string {
	var paths []string
	for _, spec := range f.Imports {
		p, _ := strconv.Unquote(spec.Path.Value)
		paths = append(paths, p)
	}
	return paths
}

func isStd(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

// TestImportBoundaries keeps the layering the deployments rely on: the
// standalone binary and the embedded mode share one implementation, so
// cmd/shiki only parses flags and runs the process; Sukimi links api and
// client, which therefore stay free of server code and third-party modules;
// plugins build against sdk alone.
func TestImportBoundaries(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	allowed := map[string][]string{
		"cmd/shiki": {module, module + "/internal/snapshot"},
		"api":       nil,
		"client":    {module + "/api"},
		"sdk":       nil,
		"sdk/":      {module + "/sdk"}, // sdk's own subpackages
	}
	_, files := goFiles(t, root)
	for rel, f := range files {
		dir := filepath.ToSlash(filepath.Dir(rel))
		key := dir
		if strings.HasPrefix(dir, "sdk/") {
			key = "sdk/"
		}
		allow, ok := allowed[key]
		for _, p := range imports(f) {
			if p == "modernc.org/sqlite" && rel != "internal/store/driver.go" {
				t.Errorf("%s imports the SQLite driver: only internal/store/driver.go may, so the driver stays swappable", rel)
			}
			if ok && !isStd(p) && !slices.Contains(allow, p) {
				t.Errorf("%s imports %s: %s may import only the standard library and %v", rel, p, key, allow)
			}
		}
	}

	mod, err := os.ReadFile(filepath.Join(root, "sdk", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`(?m)^\s*require\b`).Match(mod) {
		t.Error("sdk/go.mod requires a module: the plugin SDK has no dependencies")
	}
}

// TestFileWritesAreAtomic: Shiki replaces files through a temporary file and
// a rename (fsutil.WriteFileAtomic, or CreateTemp plus Rename), so a crash
// never leaves a half-written file where a complete one was.
func TestFileWritesAreAtomic(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	fset, files := goFiles(t, root)
	for rel, f := range files {
		if strings.HasPrefix(rel, "internal/fsutil/") {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "os" {
				return true
			}
			switch sel.Sel.Name {
			case "WriteFile", "Create":
				t.Errorf("%s: os.%s writes in place; use fsutil.WriteFileAtomic or os.CreateTemp and os.Rename",
					fset.Position(call.Pos()), sel.Sel.Name)
			case "OpenFile":
				writes := slices.ContainsFunc([]string{"O_WRONLY", "O_RDWR", "O_CREATE", "O_TRUNC", "O_APPEND"},
					func(flag string) bool { return mentions(call.Args[1], flag) })
				if len(call.Args) > 1 && writes && !mentions(call.Args[1], "O_EXCL") {
					t.Errorf("%s: os.OpenFile for writing without O_EXCL changes a file in place",
						fset.Position(call.Pos()))
				}
			}
			return true
		})
	}
}

func mentions(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// TestNoLocalOnlyNames: notes, plans and reports kept beside the checkout are
// not part of the repository, so tracked files must stand on their own
// without pointing at them.
func TestNoLocalOnlyNames(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	local := regexp.MustCompile(`(?m)\b(PLAN|CLAUDE|AGENTS)\.md\b|(^|[^\w./-])(docs|\.claude|\.agents)/`)
	self := "internal/repolint/repolint_test.go"
	walk(t, root, func(rel, path string) {
		if rel == ".gitignore" || rel == self {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0 {
			return // binary
		}
		if !local.Match(data) {
			return
		}
		for i, line := range strings.Split(string(data), "\n") {
			if m := local.FindString(line); m != "" {
				t.Errorf("%s:%d mentions %q, which is not in the repository", rel, i+1, strings.TrimSpace(m))
			}
		}
	})
}
