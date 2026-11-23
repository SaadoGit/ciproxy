//go:build e2e

// Package e2e is the end-to-end suite of milestone M2 (U2.5): the real
// `ciproxy` binary, built once, runs a real hub and a real worker as child
// processes under temporary config homes, and every scenario is driven through
// the CLI as a subprocess. Jobs run the test binary itself as a tiny portable
// tool (see tool_test.go), so a job script means the same under bash and pwsh.
//
// Nothing here touches the real ~/.ciproxy: every child gets its own
// CIPROXY_HOME, and the environment passed down carries no CIPROXY_* variable
// of the caller.
package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var (
	ciproxyBin string // the built ciproxy binary
	selfExe    string // this test binary: the job tool
	gitConfig  string // an empty global git config every child uses
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == toolArg {
		os.Exit(toolMain(os.Args[2:]))
	}
	os.Exit(testMain(m))
}

func testMain(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ciproxy-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	defer killStragglers()

	root, err := moduleRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	ciproxyBin = filepath.Join(dir, "ciproxy")
	if runtime.GOOS == "windows" {
		ciproxyBin += ".exe"
	}
	build := exec.Command("go", "build", "-o", ciproxyBin, "./cmd/ciproxy")
	build.Dir = root
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: go build ./cmd/ciproxy: %v\n%s", err, out)
		return 1
	}
	if selfExe, err = os.Executable(); err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	gitConfig = filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	return m.Run()
}

// moduleRoot is the directory holding go.mod, two levels above this package.
func moduleRoot() (string, error) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("no go.mod at %s: %w", root, err)
	}
	return root, nil
}

// baseEnv is the environment every child gets: the caller's, minus every
// CIPROXY_* variable, with git isolated from the user's own configuration.
func baseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "CIPROXY_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_CONFIG_GLOBAL="+gitConfig, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
}

// stragglers are the processes a test started and has not yet seen exit; a
// panic or a killed test must not leave a hub or a worker behind.
var (
	stragglerMu sync.Mutex
	stragglers  = map[*os.Process]struct{}{}
)

func trackProcess(p *os.Process) {
	stragglerMu.Lock()
	defer stragglerMu.Unlock()
	stragglers[p] = struct{}{}
}

func untrackProcess(p *os.Process) {
	stragglerMu.Lock()
	defer stragglerMu.Unlock()
	delete(stragglers, p)
}

func killStragglers() {
	stragglerMu.Lock()
	defer stragglerMu.Unlock()
	for p := range stragglers {
		_ = p.Kill()
	}
}
