package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/SaadoGit/ciproxy/internal/config"
)

// Init is `ciproxy init [--local] [--force]`: without --local it writes a
// `.ciproxy.yaml` skeleton into the current repository; with --local it writes
// the config home of a loopback hub with one worker on this machine, using
// freshly generated tokens that are never printed (DESIGN §1).
// --stub writes hosted CI stubs (init_stubs.go).
func Init(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("init", flag.ContinueOnError)
	set.SetOutput(stderr)
	stub := set.String("stub", "", "hosted CI stubs to write: github-actions,codemagic")
	install := set.String("install", "", "how the hosted stub gets ciproxy: release (the default for a release build) or source@REV")
	local := set.Bool("local", false, "write a loopback hub, one worker and a client block into the config home")
	force := set.Bool("force", false, "overwrite an existing .ciproxy.yaml")
	pos, code, ok := parseFlags(set, args)
	if !ok {
		return code
	}
	var err error
	switch {
	case len(pos) > 0:
		err = usagef("unexpected arguments")
	case *stub != "" || *install != "":
		err = InitStubsFlags(*stub, *install, *force, stdout, stderr)
	case *local && *force:
		err = usagef("--force does not apply to --local: it never overwrites an existing config or token; move the old files away first")
	case *local:
		err = initLocal(config.Home(), stdout)
	default:
		err = initManifest(stdout, *force)
	}
	if err != nil {
		return fail(stderr, "init", err)
	}
	return exitOK
}

var nonName = regexp.MustCompile(`[^a-z0-9]+`)

// skeleton is the manifest `init` writes: one job that runs anywhere, which
// the author replaces. project is [a-z0-9-]+.
func skeleton(project string) string {
	return fmt.Sprintf(`# ciproxy manifest: see docs/manifest.md for every field.
version: 1
project: %s
jobs:
  fast:
    run:
      - echo "replace this with your build and test commands"
groups:
  all: [fast]
`, project)
}

func initManifest(stdout io.Writer, force bool) error {
	root, err := gitOut(context.Background(), ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return usagef("not inside a git repository: run init at the top of the repository you want to run")
	}
	root = filepath.FromSlash(root)
	project := strings.Trim(nonName.ReplaceAllString(strings.ToLower(filepath.Base(root)), "-"), "-")
	if project == "" {
		project = "example-app"
	}
	path := filepath.Join(root, manifestFile)
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return usagef("%s already exists: pass --force to overwrite it", path)
	}
	if err != nil {
		return err
	}
	_, err = io.WriteString(f, skeleton(project))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "wrote %s (project %s)\nnext: edit the job, commit it, then `ciproxy run fast`\n", path, project)
	return nil
}

// Files of `init --local`, relative to the config home. The config refers to
// the token files with file: refs (§2.2), so no token sits in config.yaml.
const (
	localConfig      = "config.yaml"
	localClientToken = "secrets/client.token"
	localWorkerToken = "secrets/worker.token"
)

const localTemplate = `# Written by ` + "`ciproxy init --local`" + `: a hub and one worker on this machine.
client:
  hub: http://127.0.0.1:7878
  token: file:` + localClientToken + `
hub:
  listen: 127.0.0.1:7878
  clients: [{name: local, token: "file:` + localClientToken + `"}]
providers:
  - {id: local, type: worker, trust: local, priority: 100, token: "file:` + localWorkerToken + `"}
worker:
  {id: local, hub: "http://127.0.0.1:7878", token: "file:` + localWorkerToken + `", slots: 1}
`

func initLocal(home string, stdout io.Writer) error {
	paths := []string{localConfig, localClientToken, localWorkerToken}
	for _, rel := range paths {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if _, err := os.Lstat(p); err == nil {
			return usagef("%s already exists: init --local never overwrites; move it away to start over", p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Join(home, "secrets"), 0o700); err != nil {
		return err
	}
	var written []string
	cleanup := func(err error) error { // a failed init leaves nothing half-written
		for _, p := range written {
			_ = os.Remove(p)
		}
		return err
	}
	// Tokens first, the config last: the config's presence marks a finished init.
	for _, rel := range []string{localClientToken, localWorkerToken} {
		tok, err := newToken()
		if err != nil {
			return cleanup(err)
		}
		p, err := createPrivate(home, rel, tok+"\n")
		if err != nil {
			return cleanup(err)
		}
		written = append(written, p)
	}
	p, err := createPrivate(home, localConfig, localTemplate)
	if err != nil {
		return cleanup(err)
	}
	fmt.Fprintf(stdout, "wrote %s\nwrote %s and %s (mode 0600; the tokens are not shown)\n",
		p, filepath.Join(home, filepath.FromSlash(localClientToken)), filepath.Join(home, filepath.FromSlash(localWorkerToken)))
	fmt.Fprintln(stdout, "next: `ciproxy hub`, then `ciproxy worker`, then `ciproxy run <job>`")
	return nil
}

// newToken is 32 hex characters from crypto/rand (the config refuses values under 6 bytes).
func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// createPrivate creates home/rel with mode 0600, failing if it exists.
func createPrivate(home, rel, content string) (string, error) {
	p := filepath.Join(home, filepath.FromSlash(rel))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.WriteString(f, content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(p)
		return "", err
	}
	return p, nil
}
