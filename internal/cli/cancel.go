package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// Cancel is `ciproxy cancel <run-id>`. Canceling a run that already ended is
// not an error: the run is not running, which is what was asked for.
func Cancel(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("cancel", flag.ContinueOnError)
	set.SetOutput(stderr)
	pos, code, ok := parseFlags(set, args)
	if !ok {
		return code
	}
	if len(pos) != 1 || !idRe.MatchString(pos[0]) {
		return fail(stderr, "cancel", usagef("usage: ciproxy cancel <run-id>"))
	}
	c, err := loadClient()
	if err != nil {
		return fail(stderr, "cancel", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	run, err := c.cancel(ctx, pos[0])
	var he *hubError
	if errors.As(err, &he) && he.Code == wire.CodeStale { // 409: not active
		if run, err = c.run(ctx, pos[0], -1); err == nil {
			fmt.Fprintf(stdout, "run %s is already %s\n", run.ID, run.State)
			return exitOK
		}
	}
	if err != nil {
		return fail(stderr, "cancel", err)
	}
	fmt.Fprintf(stdout, "run %s %s\n", run.ID, run.State)
	return exitOK
}
