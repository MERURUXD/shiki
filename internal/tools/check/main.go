// Command check runs the checks CI runs, for both Go modules: gofmt,
// go vet (sdk also for the wasip1 target plugins build for) and the tests.
//
//	go run ./internal/tools/check            # before every push
//	go run ./internal/tools/check -race      # after concurrency changes; needs cgo and gcc
//	go run ./internal/tools/check -count=1   # bypass the test cache, as CI does
//
// It runs every step even after a failure and exits non-zero if any failed.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type step struct {
	name string
	dir  string // relative to the module root
	env  []string
	args []string
}

func main() {
	race := flag.Bool("race", false, "run the tests with the race detector (needs cgo and gcc)")
	count := flag.Int("count", 0, "pass -count to go test; 1 bypasses the test cache")
	flag.Parse()

	root, err := moduleRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, "check:", err)
		os.Exit(2)
	}
	test := []string{"go", "test"}
	if *race {
		test = append(test, "-race")
	}
	if *count > 0 {
		test = append(test, "-count="+strconv.Itoa(*count))
	}
	test = append(test, "./...")
	cgo := "CGO_ENABLED=0"
	if *race {
		cgo = "CGO_ENABLED=1"
	}

	steps := []step{
		{name: "gofmt", dir: ".", args: []string{"gofmt", "-l", "."}},
		{name: "vet", dir: ".", env: []string{cgo}, args: []string{"go", "vet", "./..."}},
		{name: "test", dir: ".", env: []string{cgo}, args: test},
		{name: "sdk vet", dir: "sdk", env: []string{cgo}, args: []string{"go", "vet", "./..."}},
		{name: "sdk vet wasip1", dir: "sdk", env: []string{"CGO_ENABLED=0", "GOOS=wasip1", "GOARCH=wasm"}, args: []string{"go", "vet", "./..."}},
		{name: "sdk test", dir: "sdk", env: []string{cgo}, args: test},
	}
	var failed []string
	for _, s := range steps {
		fmt.Printf("== %s: %s\n", s.name, strings.Join(s.args, " "))
		if !run(root, s) {
			failed = append(failed, s.name)
		}
	}
	if len(failed) > 0 {
		fmt.Printf("FAILED: %s\n", strings.Join(failed, ", "))
		os.Exit(1)
	}
	fmt.Println("all checks passed")
}

func run(root string, s step) bool {
	cmd := exec.Command(s.args[0], s.args[1:]...)
	cmd.Dir = filepath.Join(root, s.dir)
	cmd.Env = append(os.Environ(), s.env...)
	cmd.Stderr = os.Stderr
	if s.name == "gofmt" {
		// gofmt -l exits zero; any file it lists is a failure.
		out, err := cmd.Output()
		os.Stdout.Write(out)
		return err == nil && len(strings.TrimSpace(string(out))) == 0
	}
	cmd.Stdout = os.Stdout
	return cmd.Run() == nil
}

func moduleRoot() (string, error) {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		return "", err
	}
	mod := strings.TrimSpace(string(out))
	if mod == "" || mod == os.DevNull {
		return "", fmt.Errorf("not inside the shiki module")
	}
	return filepath.Dir(mod), nil
}
