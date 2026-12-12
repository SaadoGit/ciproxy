//go:build e2e

package e2e

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// The job tool. A job script cannot assume the same shell syntax on every
// platform, so its steps all call this test binary: `<test binary> __tool
// <command> args...`. Every command is one line of shell on both bash and
// pwsh (see toolLine).

const toolArg = "__tool"

// holdLimit bounds a held job so a test that dies cannot leave it forever.
const holdLimit = 150 * time.Second

func toolMain(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "tool: no command")
		return 2
	}
	a := args[1:]
	switch args[0] {
	case "stamp": // stamp N INTERVAL_MS: N lines "TS <unix ns>", INTERVAL_MS apart
		if len(a) != 2 {
			return toolUsage()
		}
		n, _ := strconv.Atoi(a[0])
		ms, _ := strconv.Atoi(a[1])
		for i := range n {
			if i > 0 {
				time.Sleep(time.Duration(ms) * time.Millisecond)
			}
			fmt.Printf("TS %d\n", time.Now().UnixNano())
		}
	case "shard":
		return toolMain([]string{"write", "out/part.txt", os.Getenv("CIPROXY_SHARD_INDEX") + "/" + os.Getenv("CIPROXY_SHARD_COUNT")})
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
	case "cat": // cat FILE...: "FILE <name>: <content>" or "FILE <name>: missing"
		for _, f := range a {
			b, err := os.ReadFile(f)
			if err != nil {
				fmt.Printf("FILE %s: missing\n", f)
				continue
			}
			fmt.Printf("FILE %s: %s\n", f, strings.TrimSpace(string(b)))
		}
	case "marker": // marker DIR: leave one file per execution of the job
		if len(a) != 1 {
			return toolUsage()
		}
		if err := os.MkdirAll(a[0], 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		name := fmt.Sprintf("run-%d-%d", time.Now().UnixNano(), os.Getpid())
		if err := os.WriteFile(filepath.Join(a[0], name), nil, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	case "cachecheck": // cachecheck CACHE_DIR BUILD_DIR: report what survived, then leave both
		if len(a) != 2 {
			return toolUsage()
		}
		fmt.Printf("CACHE=%s BUILD=%s\n", presence(filepath.Join(a[0], "marker")), presence(filepath.Join(a[1], "marker")))
		for _, d := range a {
			if err := os.MkdirAll(d, 0o755); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			if err := os.WriteFile(filepath.Join(d, "marker"), []byte("x"), 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
	case "hold": // hold DIR: announce, then wait for DIR/release; its content is the exit code
		if len(a) != 1 {
			return toolUsage()
		}
		return hold(a[0])
	case "secret": // secret NAME UNDECLARED DIR: prove the secret is seen without leaking it, then hold
		if len(a) != 3 {
			return toolUsage()
		}
		v, ok := os.LookupEnv(a[0])
		if !ok {
			fmt.Printf("SEEN none\n")
		} else {
			sum := sha256.Sum256([]byte(v))
			fmt.Printf("SEEN len=%d sha256=%s\n", len(v), hex.EncodeToString(sum[:]))
			// The job is careless on purpose: scrubbing must catch these.
			fmt.Printf("ECHO value=%s\n", v)
			fmt.Printf("B64 %s\n", base64.StdEncoding.EncodeToString([]byte(v)))
		}
		if _, set := os.LookupEnv(a[1]); set {
			fmt.Println("UNDECLARED=set")
		} else {
			fmt.Println("UNDECLARED=unset")
		}
		return hold(a[2])
	default:
		return toolUsage()
	}
	return 0
}

func toolUsage() int {
	fmt.Fprintln(os.Stderr, "tool: bad command or arguments")
	return 2
}

func presence(path string) string {
	if _, err := os.Stat(path); err == nil {
		return "present"
	}
	return "absent"
}

// hold records its pid as DIR/pid-<pid>, then polls for DIR/release. Its
// content, once non-empty, is the exit code. A terminated hold exits at once:
// the tool installs no signal handler.
func hold(dir string) int {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pid := os.Getpid()
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("pid-%d", pid)), nil, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("held pid=%d\n", pid)
	deadline := time.Now().Add(holdLimit)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(filepath.Join(dir, "release")); err == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				code, _ := strconv.Atoi(s)
				fmt.Printf("released code=%d\n", code)
				return code
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Println("hold: gave up waiting for release")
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
