package gitx

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Ref namespaces (DESIGN §5.3). Nothing here ever touches refs/heads or refs/tags.
const (
	txPrefix       = "refs/ciproxy/tx/"       // client: anchors a commit until the hub confirms
	incomingPrefix = "refs/ciproxy/incoming/" // hub: transient landing ref of a fetched bundle
	runsPrefix     = "refs/ciproxy/runs/"     // hub: the pin of a run's commit
	txMaxAge       = time.Hour
	maxHaveTips    = 64
)

// Bundle is a client-side bundle file whose commit is anchored by a tx ref.
type Bundle struct {
	Path    string // bundle file in the OS temp dir
	repoDir string
	ref     string
}

// CreateBundle anchors commit with refs/ciproxy/tx/<unix_s>-<rand> and bundles it
// excluding the subset of have that exists in repoDir (nil have = full bundle).
// The caller uploads Path, then calls Confirm once the hub has pinned the
// commit, and Close to remove the file. Until Confirm the tx ref keeps the
// commit alive; SweepTxRefs removes it after an hour.
func CreateBundle(ctx context.Context, repoDir, commit string, have []string, now time.Time) (*Bundle, error) {
	if err := checkSHA(commit); err != nil {
		return nil, err
	}
	r, err := randHex()
	if err != nil {
		return nil, err
	}
	b := &Bundle{repoDir: repoDir, ref: txPrefix + strconv.FormatInt(now.Unix(), 10) + "-" + r}
	if _, err := in(repoDir).git(ctx, "update-ref", b.ref, commit); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp("", "ciproxy-*.bundle")
	if err != nil {
		_ = b.Confirm(ctx)
		return nil, err
	}
	_ = f.Close()
	b.Path = f.Name()
	if err := writeBundle(ctx, repoDir, b.ref, have, b.Path); err != nil {
		_ = b.Close()
		_ = b.Confirm(ctx)
		return nil, err
	}
	return b, nil
}

// Full rewrites Path as a full bundle: the retry after `409 need_full`.
func (b *Bundle) Full(ctx context.Context) error {
	return writeBundle(ctx, b.repoDir, b.ref, nil, b.Path)
}

// Confirm deletes the tx ref: the hub has pinned the commit.
func (b *Bundle) Confirm(ctx context.Context) error {
	_, err := in(b.repoDir).git(context.WithoutCancel(ctx), "update-ref", "-d", b.ref)
	return err
}

// Close removes the bundle file. It is safe to call twice.
func (b *Bundle) Close() error {
	if err := os.Remove(b.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SweepTxRefs deletes tx refs older than one hour, judged by the unix time in
// their name (a leftover of an upload that never got confirmed).
func SweepTxRefs(ctx context.Context, repoDir string, now time.Time) error {
	out, err := in(repoDir).out(ctx, "for-each-ref", "--format=%(refname)", txPrefix)
	if err != nil {
		return err
	}
	var cmds strings.Builder
	for _, ref := range strings.Fields(out) {
		name, _, _ := strings.Cut(strings.TrimPrefix(ref, txPrefix), "-")
		sec, err := strconv.ParseInt(name, 10, 64)
		if err == nil && now.Sub(time.Unix(sec, 0)) > txMaxAge {
			cmds.WriteString("delete " + ref + "\n")
		}
	}
	if cmds.Len() == 0 {
		return nil
	}
	_, err = runner{dir: repoDir, stdin: strings.NewReader(cmds.String())}.git(ctx, "update-ref", "--stdin")
	return err
}

// HaveTips lists the commits a repository pinned for runs (newest runs last,
// at most 64): the `have` of the submit response and of a worker's bundle request.
// A missing repository has none.
func HaveTips(ctx context.Context, bareDir string) ([]string, error) {
	if _, err := os.Stat(filepath.Join(bareDir, "HEAD")); err != nil {
		return nil, nil
	}
	out, err := in(bareDir).out(ctx, "for-each-ref", "--format=%(objectname)", runsPrefix)
	if err != nil {
		return nil, err
	}
	var tips []string
	seen := map[string]bool{}
	for _, sha := range strings.Fields(out) {
		if !seen[sha] {
			seen[sha] = true
			tips = append(tips, sha)
		}
	}
	if len(tips) > maxHaveTips {
		tips = tips[len(tips)-maxHaveTips:]
	}
	return tips, nil
}

// Pinned reports whether refs/ciproxy/runs/<runID> already points at commit
// (restart recovery, §5.3 step 4).
func Pinned(ctx context.Context, bareDir, runID, commit string) bool {
	if checkRunID(runID) != nil {
		return false
	}
	got, err := in(bareDir).out(ctx, "rev-parse", "--verify", "--quiet", runsPrefix+runID+"^{commit}")
	return err == nil && got == commit
}

// PinIfPresent pins commit for runID when the repository already holds it
// (§5.3 step 4: no bundle needed) and reports whether it did.
func PinIfPresent(ctx context.Context, bareDir, runID, commit string) (bool, error) {
	if err := checkPin(runID, commit); err != nil {
		return false, err
	}
	if _, err := in(bareDir).out(ctx, "rev-parse", "--verify", "--quiet", commit+"^{commit}"); err != nil {
		return false, nil
	}
	_, err := in(bareDir).git(ctx, "update-ref", runsPrefix+runID, commit)
	return err == nil, err
}

// VerifyAndPin is the hub's intake (§5.3 step 3): verify the bundle, fetch it
// into refs/ciproxy/incoming/<runID>, require that it is exactly commit, then pin
// refs/ciproxy/runs/<runID>. The incoming ref never outlives the call. Missing
// prerequisites give ErrNeedFull, a different commit ErrWrongCommit. The caller
// holds the per-project lock; a repeated call for a pinned run does nothing.
func VerifyAndPin(ctx context.Context, bareDir, bundlePath, runID, commit string) error {
	if err := checkPin(runID, commit); err != nil {
		return err
	}
	if Pinned(ctx, bareDir, runID, commit) {
		return nil
	}
	if err := ensureBare(ctx, bareDir); err != nil {
		return err
	}
	heads, err := verifiedHeads(ctx, bareDir, bundlePath)
	if err != nil {
		return err
	}
	src := ""
	for ref, sha := range heads {
		if sha == commit {
			src = ref
		}
	}
	if src == "" {
		return fmt.Errorf("%w: %s", ErrWrongCommit, commit)
	}
	incoming := incomingPrefix + runID
	defer func() { _, _ = in(bareDir).git(context.WithoutCancel(ctx), "update-ref", "-d", incoming) }()
	if err := fetchRefs(ctx, bareDir, bundlePath, "+"+src+":"+incoming); err != nil {
		return err
	}
	got, err := in(bareDir).out(ctx, "rev-parse", "--verify", incoming+"^{commit}")
	if err != nil {
		return err
	}
	if got != commit {
		return fmt.Errorf("%w: got %s, want %s", ErrWrongCommit, got, commit)
	}
	_, err = in(bareDir).git(ctx, "update-ref", runsPrefix+runID, commit)
	return err
}

// LeaseBundle writes the bundle a worker fetches for a pinned run: the run's
// ref, excluding the subset of have the hub holds. An exact match carries
// just the new ref and requires that commit. The caller removes the file.
func LeaseBundle(ctx context.Context, bareDir, runID string, have []string) (string, error) {
	if err := checkRunID(runID); err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "ciproxy-*.bundle")
	if err != nil {
		return "", err
	}
	_ = f.Close()
	if err := writeLeaseBundle(ctx, bareDir, runsPrefix+runID, have, f.Name()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func writeLeaseBundle(ctx context.Context, dir, ref string, have []string, out string) error {
	if len(have) == 0 {
		return writeBundle(ctx, dir, ref, nil, out)
	}
	commit, err := ResolveCommit(ctx, dir, ref)
	if err != nil {
		return err
	}
	if !slices.Contains(have, commit) {
		return writeBundle(ctx, dir, ref, have, out)
	}

	// git bundle create refuses an empty revision range. A v2 bundle can
	// advertise a ref to a prerequisite, with a Git-generated empty pack.
	// A stale mirror fails bundle verify and retries without have as usual.
	pack, err := in(dir).git(ctx, "pack-objects", "--stdout")
	if err != nil {
		return err
	}
	header := fmt.Sprintf("# v2 git bundle\n-%s existing commit\n%s %s\n\n", commit, commit, ref)
	return os.WriteFile(out, append([]byte(header), pack...), 0o600)
}

// FetchBundle is the worker side: it fetches every ref of a hub bundle into the
// bare mirror at mirrorDir (created when missing) under the same name.
// Missing prerequisites give ErrNeedFull.
func FetchBundle(ctx context.Context, mirrorDir, bundlePath string) error {
	if err := ensureBare(ctx, mirrorDir); err != nil {
		return err
	}
	heads, err := verifiedHeads(ctx, mirrorDir, bundlePath)
	if err != nil {
		return err
	}
	var specs []string
	for ref := range heads {
		specs = append(specs, "+"+ref+":"+ref)
	}
	return fetchRefs(ctx, mirrorDir, bundlePath, specs...)
}

func checkPin(runID, commit string) error {
	if err := checkRunID(runID); err != nil {
		return err
	}
	return checkSHA(commit)
}

func randHex() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func ensureBare(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_, err := in(dir).git(ctx, "-c", "init.defaultBranch=main", "init", "--bare", "--quiet", ".")
	return err
}

// writeBundle bundles ref excluding the subset of have that exists in dir.
func writeBundle(ctx context.Context, dir, ref string, have []string, out string) error {
	keep, err := localSubset(ctx, dir, have)
	if err != nil {
		return err
	}
	args := []string{"bundle", "create", "--quiet", out, ref}
	if len(keep) > 0 {
		args = append(append(args, "--not"), keep...)
	}
	_, err = in(dir).git(ctx, args...)
	if len(keep) > 0 && stderrHas(err, "empty bundle") {
		return writeBundle(ctx, dir, ref, nil, out)
	}
	return err
}

// localSubset returns the well-formed commits of have that exist in dir.
func localSubset(ctx context.Context, dir string, have []string) ([]string, error) {
	var input strings.Builder
	for _, sha := range have {
		if shaRe.MatchString(sha) {
			input.WriteString(sha + "\n")
		}
	}
	if input.Len() == 0 {
		return nil, nil
	}
	out, err := runner{dir: dir, stdin: strings.NewReader(input.String())}.out(ctx, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	var keep []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[1] == "commit" {
			keep = append(keep, f[0])
		}
	}
	return keep, nil
}

// verifiedHeads checks the bundle against the repository (ErrNeedFull when
// prerequisites are missing) and returns its refs.
func verifiedHeads(ctx context.Context, dir, bundlePath string) (map[string]string, error) {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return nil, err
	}
	if _, err := in(dir).git(ctx, "bundle", "verify", abs); err != nil {
		if stderrHas(err, "prerequisite") {
			return nil, ErrNeedFull
		}
		return nil, err
	}
	out, err := in(dir).out(ctx, "bundle", "list-heads", abs)
	if err != nil {
		return nil, err
	}
	heads := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			heads[ref] = sha
		}
	}
	if len(heads) == 0 {
		return nil, fmt.Errorf("%w: bundle has no refs", ErrWrongCommit)
	}
	return heads, nil
}

func fetchRefs(ctx context.Context, dir, bundlePath string, specs ...string) error {
	abs, err := filepath.Abs(bundlePath)
	if err != nil {
		return err
	}
	args := append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", abs}, specs...)
	_, err = in(dir).git(ctx, args...)
	return err
}
