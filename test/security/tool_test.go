//go:build e2e

package security

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// The job tool. Job steps call this test binary, `<test binary> __tool
// <command> args...`, so a step means the same under bash and pwsh. Several
// commands are careless on purpose: they print credentials the scrubbers must
// catch.

const toolArg = "__tool"

// holdLimit bounds a held job so a test that dies cannot leave it forever.
const holdLimit = 120 * time.Second

func toolMain(args []string) int {
	if len(args) == 0 {
		return toolUsage()
	}
	a := args[1:]
	switch args[0] {
	case "leakenv": // leakenv NAME...: print each variable raw, base64 and URL-encoded, or "unset"
		for _, n := range a {
			v, ok := os.LookupEnv(n)
			if !ok {
				fmt.Printf("ENV %s=unset\n", n)
				continue
			}
			fmt.Printf("ENV %s=set\nRAW %s\nB64 %s\nURL %s\n", n, v,
				base64.StdEncoding.EncodeToString([]byte(v)), url.QueryEscape(v))
		}
	case "leakfile": // leakfile FILE...: print each file's content raw and base64
		for _, f := range a {
			b, err := os.ReadFile(f)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			v := strings.TrimSpace(string(b))
			fmt.Printf("FILE %s\nFILE64 %s\n", v, base64.StdEncoding.EncodeToString([]byte(v)))
		}
	case "split": // split FILE PAUSE_MS: print the file's content in two halves, PAUSE_MS apart
		if len(a) != 2 {
			return toolUsage()
		}
		b, err := os.ReadFile(a[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return split(strings.TrimSpace(string(b)), a[1])
	case "splitenv": // splitenv NAME PAUSE_MS: the same for an environment variable
		if len(a) != 2 {
			return toolUsage()
		}
		return split(os.Getenv(a[0]), a[1])
	case "envscan": // envscan FILE...: whether any environment value contains each file's content
		env := os.Environ()
		for i, f := range a {
			b, err := os.ReadFile(f)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			v, found := strings.TrimSpace(string(b)), false
			for _, kv := range env {
				if strings.Contains(kv, v) {
					found = true
				}
			}
			fmt.Printf("ENVSCAN %d=%v\n", i, found)
		}
	case "write": // write PATH CONTENT
		if len(a) != 2 {
			return toolUsage()
		}
		if err := os.MkdirAll(filepath.Dir(a[0]), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := os.WriteFile(a[0], []byte(a[1]), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	case "marker": // marker DIR: leave one file per execution
		if len(a) != 1 {
			return toolUsage()
		}
		if err := os.MkdirAll(a[0], 0o755); err != nil {
			return 1
		}
		if err := os.WriteFile(filepath.Join(a[0], fmt.Sprintf("ran-%d", os.Getpid())), nil, 0o644); err != nil {
			return 1
		}
	case "hold": // hold DIR: announce in DIR, then wait for DIR/release
		if len(a) != 1 {
			return toolUsage()
		}
		return hold(a[0])
	default:
		return toolUsage()
	}
	return 0
}

func split(v, pause string) int {
	ms, err := strconv.Atoi(pause)
	if err != nil || len(v) < 2 {
		return toolUsage()
	}
	fmt.Print("SPLIT " + v[:len(v)/2]) // os.Stdout is unbuffered: this half is on the pipe now
	time.Sleep(time.Duration(ms) * time.Millisecond)
	fmt.Println(v[len(v)/2:] + " END")
	return 0
}

func toolUsage() int {
	fmt.Fprintln(os.Stderr, "tool: bad command or arguments")
	return 2
}

// hold writes DIR/held, then polls for DIR/release.
func hold(dir string) int {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 1
	}
	if err := os.WriteFile(filepath.Join(dir, "held"), nil, 0o644); err != nil {
		return 1
	}
	deadline := time.Now().Add(holdLimit)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
			return 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 99
}

// toolLine is the one shell line that runs the tool with args, valid in the
// platform's default job shell (bash, or pwsh on Windows).
func toolLine(args ...string) string {
	parts := []string{shellQuote(selfExe), toolArg}
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	line := strings.Join(parts, " ")
	if runtime.GOOS == "windows" {
		return "& " + line
	}
	return line
}

func shellQuote(s string) string {
	if runtime.GOOS == "windows" {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
