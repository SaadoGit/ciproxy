package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/SaadoGit/ciproxy/internal/contain"
	"github.com/SaadoGit/ciproxy/internal/execjob"
	"github.com/SaadoGit/ciproxy/internal/manifest"
	"github.com/SaadoGit/ciproxy/internal/stubs"
)

// Exit codes of `ciproxy exec` beyond the job's own (DESIGN §1, §3.2): 86 is
// execjob.ExitSHAMismatch, 64 and 70 are exitUsage and exitInfra.

// defaultExecOut is the output directory a hosted stub uploads (frozen in stubs).
const defaultExecOut = stubs.OutDir

// Exec is `ciproxy exec <job>`: run one job of the manifest in the current
// checkout, no hub (DESIGN §1). The job's output goes to stdout, ciproxy's own
// messages to stderr. It exits with the job's code, 86 when the checkout is not
// --expect-sha, 124 on a timeout, 130 when interrupted, 64 on a usage or
// manifest error and 70 when the executor itself failed. An interrupt stops
// the job gracefully and leaves no result file.
func Exec(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return execIn(ctx, ".", args, stdout, stderr)
}

// execIn is Exec in checkout dir, with the secrets of the process environment.
func execIn(ctx context.Context, dir string, args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("exec", flag.ContinueOnError)
	set.SetOutput(stderr)
	expect := set.String("expect-sha", "", "fail with exit 86 unless the checkout is at commit `SHA`")
	attempt := set.String("attempt", "", "attempt `ID` recorded in the result file")
	plan := set.Bool("plan", false, "print the cache key, restore key and paths as JSON and run nothing")
	out := set.String("out", defaultExecOut, "`DIR` for the result file and the artifacts")
	pos, code, ok := parseFlags(set, args)
	if !ok {
		return code
	}
	switch {
	case len(pos) != 1 || !nameRe.MatchString(pos[0]):
		return fail(stderr, "exec", usagef("usage: ciproxy exec <job> [--expect-sha SHA] [--attempt ID] [--plan] [--out DIR]"))
	case *attempt != "" && !idRe.MatchString(*attempt):
		return fail(stderr, "exec", usagef("--attempt: %q is not an attempt ID", *attempt))
	}
	m, job, err := loadJob(dir, pos[0])
	if err != nil {
		return fail(stderr, "exec", err)
	}
	osName, arch := execjob.HostPlatform()
	if *plan {
		key, restoreKey, paths, err := execjob.Plan(job, osName, arch, dir)
		if err != nil {
			return fail(stderr, "exec", usagef("%v", err))
		}
		if paths == nil {
			paths = []string{}
		}
		// The one JSON object `exec --plan` prints; the hosted stubs feed it to
		// the provider's cache step (§7.2). Its shape is frozen in stubs.
		if err := writeJSON(stdout, stubs.CachePlan{Key: key, RestoreKey: restoreKey, Paths: paths}); err != nil {
			return fail(stderr, "exec", err)
		}
		return exitOK
	}

	secrets := map[string]string{}
	for _, name := range job.Secrets {
		v := os.Getenv(name) // hosted stubs bind a declared secret to the job's step (§6.2)
		if v == "" {
			return fail(stderr, "exec", usagef("secret %s is declared by job %s but not set in the environment", name, job.Name))
		}
		secrets[name] = v
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fail(stderr, "exec", err)
	}
	spec := execjob.Spec{Job: job, Project: m.Project, Attempt: *attempt, ExpectedSHA: *expect,
		Dir: absDir, OutDir: absOut(absDir, *out), Secrets: secrets, Log: stdout}
	// Only a `fallback: native` job needs to know; others never probe Docker.
	if job.Container != nil && job.Container.Fallback == manifest.ContainerFallbackNative {
		spec.NoDocker = !contain.DockerAvailable()
	}
	res, err := execjob.Run(ctx, spec)
	if err != nil {
		return fail(stderr, "exec", err)
	}
	fmt.Fprintf(stderr, "ciproxy exec: job %s %s (exit %d)\n", job.Name, res.Wire.Outcome, res.Wire.ExitCode)
	return res.Wire.ExitCode
}

// loadJob reads the manifest of the checkout at dir and returns the effective
// form of one job.
func loadJob(dir, name string) (*manifest.Manifest, manifest.Job, error) {
	data, err := os.ReadFile(filepath.Join(dir, manifestFile))
	if err != nil {
		return nil, manifest.Job{}, usagef("%v", err)
	}
	m, err := manifest.Parse(data)
	if err != nil {
		return nil, manifest.Job{}, usagef("%s: %v", manifestFile, err)
	}
	if _, ok := m.Jobs[name]; !ok {
		return nil, manifest.Job{}, usagef("exec runs one job: %q is not a job of %s", name, manifestFile)
	}
	jobs, err := m.Expand(name)
	if err != nil {
		return nil, manifest.Job{}, usagef("%v", err)
	}
	for _, j := range jobs {
		if j.Name == name {
			return m, j, nil
		}
	}
	return nil, manifest.Job{}, errors.New("job missing from its own expansion")
}

// absOut resolves --out: relative to the checkout.
func absOut(dir, out string) string {
	if filepath.IsAbs(out) {
		return out
	}
	return filepath.Join(dir, out)
}
