//go:build e2e

// Package security is the security suite of milestone M4 (U4.2): one test per
// claim of docs/security.md, each against the real `ciproxy` binary. A real
// hub (and, where a claim needs one, a real worker) runs as a child process
// under a temporary CIPROXY_HOME. Where a claim is about the worker protocol,
// the test plays the worker itself over raw HTTP, so it can send exactly the
// request a hostile or confused caller would.
//
// Every credential is generated at runtime; nothing token-shaped is written in
// this source. Nothing here touches the real ~/.ciproxy.
package security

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
	dir, err := os.MkdirTemp("", "ciproxy-security-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "security:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	defer killStragglers()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		fmt.Fprintln(os.Stderr, "security:", err)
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
		fmt.Fprintf(os.Stderr, "security: go build ./cmd/ciproxy: %v\n%s", err, out)
		return 1
	}
	if selfExe, err = os.Executable(); err != nil {
		fmt.Fprintln(os.Stderr, "security:", err)
		return 1
	}
	gitConfig = filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(gitConfig, nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "security:", err)
		return 1
	}
	return m.Run()
}

// baseEnv is the environment every child gets: the caller's, minus every
// CIPROXY_* and proxy variable, with git isolated from the user's own
// configuration.
func baseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		up := strings.ToUpper(kv)
		if strings.HasPrefix(up, "CIPROXY_") || strings.HasPrefix(up, "HTTP_PROXY=") ||
			strings.HasPrefix(up, "HTTPS_PROXY=") || strings.HasPrefix(up, "ALL_PROXY=") || strings.HasPrefix(up, "NO_PROXY=") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_CONFIG_GLOBAL="+gitConfig, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
}

// stragglers are the processes a test started and has not yet seen exit.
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
