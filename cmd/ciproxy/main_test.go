package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	stubs := []string{"worker", "run", "exec", "status", "cancel", "providers", "init"}
	for _, cmd := range stubs {
		t.Run(cmd, func(t *testing.T) {
			var out, errb bytes.Buffer
			if got := run([]string{cmd}, &out, &errb); got != 64 {
				t.Fatalf("exit = %d, want 64", got)
			}
			if want := "ciproxy " + cmd + ": not implemented"; !strings.Contains(errb.String(), want) {
				t.Fatalf("stderr = %q, want it to contain %q", errb.String(), want)
			}
			if out.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", out.String())
			}
		})
	}

	t.Run("hub is wired", func(t *testing.T) {
		var out, errb bytes.Buffer
		// A bad flag fails in flag parsing, before any config or file is read.
		if got := run([]string{"hub", "--no-such-flag"}, &out, &errb); got != 64 {
			t.Fatalf("exit = %d, want 64", got)
		}
		if strings.Contains(errb.String(), "not implemented") {
			t.Fatalf("hub still a stub: %q", errb.String())
		}
	})

	t.Run("version", func(t *testing.T) {
		var out, errb bytes.Buffer
		if got := run([]string{"version"}, &out, &errb); got != 0 {
			t.Fatalf("exit = %d, want 0", got)
		}
		if out.String() != "ciproxy dev\n" {
			t.Fatalf("stdout = %q, want %q", out.String(), "ciproxy dev\n")
		}
	})

	t.Run("unknown", func(t *testing.T) {
		var out, errb bytes.Buffer
		if got := run([]string{"bogus"}, &out, &errb); got != 64 {
			t.Fatalf("exit = %d, want 64", got)
		}
		if !strings.Contains(errb.String(), "unknown command") {
			t.Fatalf("stderr = %q, want unknown command message", errb.String())
		}
	})

	t.Run("no args", func(t *testing.T) {
		var out, errb bytes.Buffer
		if got := run(nil, &out, &errb); got != 64 {
			t.Fatalf("exit = %d, want 64", got)
		}
		if !strings.Contains(errb.String(), "usage:") {
			t.Fatalf("stderr = %q, want usage", errb.String())
		}
	})

	for _, h := range []string{"-h", "--help", "help"} {
		t.Run("help "+h, func(t *testing.T) {
			var out, errb bytes.Buffer
			if got := run([]string{h}, &out, &errb); got != 0 {
				t.Fatalf("exit = %d, want 0", got)
			}
			for _, c := range []string{"hub", "worker", "run", "exec", "status", "cancel", "providers", "init", "version"} {
				if !strings.Contains(errb.String(), "  "+c+"\n") {
					t.Fatalf("usage lacks command %q: %q", c, errb.String())
				}
			}
		})
	}
}
