package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/workerd"
)

// Worker is `ciproxy worker --config PATH`: the executor daemon. It dials the
// hub named by the `worker:` block, runs the leases it is given and keeps
// going until SIGINT or SIGTERM, then cancels its jobs, posts what can be
// posted and exits 0.
func Worker(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return workerWith(ctx, args, stdout, stderr)
}

// workerWith is Worker with the stop signal as a context.
func workerWith(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("worker", flag.ContinueOnError)
	set.SetOutput(stderr)
	home := config.Home()
	cfgPath := set.String("config", filepath.Join(home, "config.yaml"), "worker config file")
	if err := set.Parse(args); err != nil {
		return exitUsage
	}
	if set.NArg() > 0 {
		return fail(stderr, "worker", usagef("unexpected arguments"))
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fail(stderr, "worker", usagef("%v", err))
	}
	w := cfg.Worker
	if w == nil {
		return fail(stderr, "worker", usagef("%s has no worker: block", *cfgPath))
	}
	token, err := cfg.Resolve(w.Token) // its error never carries the value
	if err != nil {
		return fail(stderr, "worker", usagef("worker.token: %v", err))
	}
	inHome := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(home, p)
	}
	if w.BackupHub != "" {
		fmt.Fprintf(stdout, "ciproxy worker %s: syncing with %s (backup %s)\n", w.ID, w.Hub, w.BackupHub)
	} else {
		fmt.Fprintf(stdout, "ciproxy worker %s: syncing with %s\n", w.ID, w.Hub)
	}
	err = workerd.Run(ctx, workerd.Options{Hub: w.Hub, BackupHub: w.BackupHub, Token: token, CA: inHome(w.CA), ID: w.ID, Slots: w.Slots,
		Tags: w.Tags, WorkDir: inHome(w.WorkDir), MaxCPU: w.MaxCPU, MinFreeMemMB: w.MinFreeMemMB, Version: Version,
		MaxWorkGB: w.MaxWorkGB, MinFreeDiskGB: w.MinFreeDiskGB, WSTTL: w.WSTTL.Std(), DockerMaxGB: w.DockerMaxGB, DockerOnly: w.DockerOnly,
		Logf: func(format string, a ...any) { fmt.Fprintf(stderr, "ciproxy worker: "+format+"\n", a...) }})
	if err != nil {
		fmt.Fprintf(stderr, "ciproxy worker: %v\n", err)
		return exitFailed
	}
	return exitOK
}
