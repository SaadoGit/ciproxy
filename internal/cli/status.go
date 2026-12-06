package cli

import (
	"bytes"
	"context"
	"flag"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// statusPoll is how often `status --watch` without a run ID asks again.
var statusPoll = 2 * time.Second

// Status is `ciproxy status [run-id] [--json] [--watch]`: the recent runs, the
// queue and the providers, or one run with its legs and attempts. --watch
// prints again whenever the answer changes; for one run it ends when the run
// does, otherwise it runs until interrupted.
func Status(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("status", flag.ContinueOnError)
	set.SetOutput(stderr)
	asJSON := set.Bool("json", false, "print JSON: one object, or one per change with --watch")
	watch := set.Bool("watch", false, "print again whenever the answer changes")
	pos, code, ok := parseFlags(set, args)
	if !ok {
		return code
	}
	if len(pos) > 1 || (len(pos) == 1 && !idRe.MatchString(pos[0])) {
		return fail(stderr, "status", usagef("usage: ciproxy status [run-id] [--json] [--watch]"))
	}
	c, err := loadClient()
	if err != nil {
		return fail(stderr, "status", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var last []byte // the last text printed: --watch prints only a change
	show := func(v any, text func(io.Writer)) {
		var buf bytes.Buffer
		if *asJSON {
			_ = writeJSON(&buf, v)
		} else {
			text(&buf)
		}
		if !bytes.Equal(buf.Bytes(), last) {
			_, _ = stdout.Write(buf.Bytes())
			last = buf.Bytes()
		}
	}

	if len(pos) == 1 {
		version := int64(-1)
		for {
			run, err := c.run(ctx, pos[0], version)
			if err != nil {
				return fail(stderr, "status", err)
			}
			version = run.Version
			show(run, func(w io.Writer) { printRun(w, run) })
			if !*watch || run.State != wire.RunActive {
				return exitOK
			}
		}
	}
	for {
		st, err := c.status(ctx)
		if err != nil {
			return fail(stderr, "status", err)
		}
		show(st, func(w io.Writer) { printStatus(w, st) })
		if !*watch {
			return exitOK
		}
		select {
		case <-ctx.Done():
			return exitInterrupted
		case <-time.After(statusPoll):
		}
	}
}
