package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ciproxy/ciproxy/internal/manifest"
	"github.com/ciproxy/ciproxy/internal/stubs"
)

// stubFiles are the hosted stubs `init --stub` can write: the stub's name, the
// file it writes (relative to the repository root) and its generator.
var stubFiles = map[string]struct {
	path string
	gen  func(*manifest.Manifest, stubs.Install) ([]byte, error)
}{
	"github-actions": {stubs.GitHubPath, stubs.GitHub},
	"codemagic":      {stubs.CodemagicPath, stubs.Codemagic},
}

// InitStubsFlags is `init --stub NAMES --install MODE` (DESIGN §1): it finds the
// repository root from the current directory, reads its .ciproxy.yaml and writes
// the stubs there. There is no default install mode before M4: `release` has no
// published archive yet and `source@REV` needs a revision only the owner knows.
func InitStubsFlags(stub, install string, force bool, stdout, stderr io.Writer) error {
	if stub == "" {
		return usagef("--install applies to --stub: pass --stub github-actions,codemagic")
	}
	if install == "" {
		return usagef("--stub needs --install release or --install source@REV (a full commit SHA or a tag of ciproxy)")
	}
	in, err := stubs.ParseInstall(install)
	if err != nil {
		return usagef("%v", err)
	}
	root, err := gitOut(context.Background(), ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return usagef("not inside a git repository: run init at the top of the repository you want to run")
	}
	return InitStubs(filepath.FromSlash(root), strings.Split(stub, ","), in, force, nil, stdout, stderr)
}

// InitStubs writes the named hosted stubs into repoDir for manifest m (read from
// repoDir/.ciproxy.yaml when m is nil). Nothing is written unless every stub
// generates and, without force, no target exists. It prints the files, the
// push-trigger duty of §5.4 and the setup steps; it never prints a secret value
// (it never has one: hosted secrets live in the provider's store, §6.2).
func InitStubs(repoDir string, names []string, install stubs.Install, force bool, m *manifest.Manifest, stdout, stderr io.Writer) error {
	var chosen []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		switch _, ok := stubFiles[n]; {
		case n == "xcode-cloud":
			return usagef("xcode-cloud has no stub: it runs the workflows configured in App Store Connect")
		case !ok:
			return usagef("--stub %q: want github-actions or codemagic", n)
		case !slices.Contains(chosen, n):
			chosen = append(chosen, n)
		}
	}
	if len(chosen) == 0 {
		return usagef("--stub: name at least one of github-actions, codemagic")
	}
	if m == nil {
		data, err := os.ReadFile(filepath.Join(repoDir, manifestFile))
		if errors.Is(err, fs.ErrNotExist) {
			return usagef("%s not found in %s: run `ciproxy init` first", manifestFile, repoDir)
		}
		if err != nil {
			return err
		}
		if m, err = manifest.Parse(data); err != nil {
			return usagef("%s: %v", manifestFile, err)
		}
	}
	content := map[string][]byte{}
	var existing []string
	for _, n := range chosen {
		data, err := stubFiles[n].gen(m, install)
		if err != nil {
			return usagef("%s stub: %v", n, err)
		}
		content[n] = data
		if _, err := os.Lstat(filepath.Join(repoDir, filepath.FromSlash(stubFiles[n].path))); err == nil {
			existing = append(existing, stubFiles[n].path)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if len(existing) > 0 && !force {
		return usagef("%s already exists: pass --force to overwrite it (the stub is generated whole, merge your changes by hand)", strings.Join(existing, " and "))
	}
	for _, n := range chosen {
		p := filepath.Join(repoDir, filepath.FromSlash(stubFiles[n].path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, content[n], 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "wrote %s\n", p)
	}
	if install.Mode == stubs.InstallRelease && stubs.HasPlaceholderChecksums() {
		fmt.Fprintln(stderr, "warning: install mode release has no published ciproxy release yet (its checksums are placeholders), so the stub fails at verification; use --install source@REV until the first release")
	}
	printStubGuide(stdout, chosen, m)
	return nil
}

// printStubGuide is the push-trigger duty of DESIGN §5.4 and the setup steps.
func printStubGuide(w io.Writer, chosen []string, m *manifest.Manifest) {
	fmt.Fprint(w, `
push triggers: with ephemeral_refs on, ciproxy publishes unpublished commits to branches named _ciproxy/<run-id>.
  Exclude _ciproxy/** from every push-triggered workflow (on.push.branches-ignore: ['_ciproxy/**']) and
  every Codemagic start condition. Where that cannot be guaranteed, point the project's remote at a dedicated
  CI mirror, or leave ephemeral_refs off so unpublished commits stay on workers.
`)
	secrets := map[string][]string{}
	for name, j := range m.Jobs {
		for _, s := range j.Secrets {
			secrets[s] = append(secrets[s], name)
		}
	}
	for _, n := range chosen {
		switch n {
		case "github-actions":
			fmt.Fprintf(w, "\ngithub-actions next:\n  1. commit %s to the default branch: GitHub runs the workflow as it is there\n", stubs.GitHubPath)
			fmt.Fprintln(w, "  2. add a github-actions provider to the hub config with workflow: ciproxy.yml (docs/DESIGN.md section 2.2)")
			for _, s := range slices.Sorted(maps.Keys(secrets)) {
				fmt.Fprintf(w, "  3. add repository secret %s: the stub binds it only for job %s\n", s, strings.Join(slices.Sorted(slices.Values(secrets[s])), ", "))
			}
		case "codemagic":
			fmt.Fprintf(w, "\ncodemagic next:\n  1. commit %s to the branch Codemagic builds: it reads the file from that branch\n", stubs.CodemagicPath)
			fmt.Fprintln(w, "  2. add a codemagic provider with the app_id and workflows: {macos/arm64: ciproxy-macos} (docs/DESIGN.md section 2.2)")
			if len(secrets) > 0 {
				fmt.Fprintf(w, "  3. add %s as encrypted variables of the app: Codemagic cannot bind one per job, but exec gives a job only the secrets it declares\n", strings.Join(slices.Sorted(maps.Keys(secrets)), ", "))
			}
		}
	}
}
