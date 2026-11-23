package gitx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Remote refs (DESIGN §5.4): the hub's view of the SCM remote, kept in its
// bare repository as refs/remotes/origin/*, and compare-and-set pushes and
// deletes of hub-owned branches under refs/heads/_ciproxy/.
//
// The publication token reaches git only through GIT_CONFIG_COUNT /
// GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n, as an http.<url>.extraHeader scoped to
// the remote URL with redirects off, so it goes to that origin only. It never
// appears in argv, in a URL, in a repository's config or in an error (I8).

const (
	trackPrefix = "refs/remotes/origin/"
	// OwnedPrefix is the namespace of hub-owned branches. PushCreate and
	// DeleteIfAt refuse any other ref, so a user branch can never be written
	// or deleted through them (I7).
	OwnedPrefix = "refs/heads/_ciproxy/"
	ownedTrack  = trackPrefix + "_ciproxy/"
)

var (
	// ErrRefRejected: the remote refused the update (a hook, a ruleset, a
	// protected branch). Nothing changed on the remote.
	ErrRefRejected = errors.New("gitx: the remote rejected the ref update")
	// ErrRefLease: the compare-and-set failed: the ref exists (PushCreate) or
	// is not at the expected commit (DeleteIfAt), as far as the remote said.
	ErrRefLease = errors.New("gitx: the remote ref is not in the expected state")

	ownedRe = regexp.MustCompile(`^refs/heads/_ciproxy/[A-Za-z0-9_-]{1,64}$`)

	remoteVersionOnce sync.Once
	remoteVersionErr  error
)

// checkRemoteVersion requires git >= 2.31, the first with GIT_CONFIG_COUNT;
// an older git would silently drop the credential.
func checkRemoteVersion() error {
	remoteVersionOnce.Do(func() {
		out, err := exec.CommandContext(context.Background(), "git", "--version").Output()
		if err != nil {
			remoteVersionErr = fmt.Errorf("gitx: git is not runnable: %w", err)
			return
		}
		m := verRe.FindStringSubmatch(string(out))
		if m == nil {
			remoteVersionErr = fmt.Errorf("gitx: cannot parse %q", strings.TrimSpace(string(out)))
			return
		}
		major, _ := strconv.Atoi(m[1])
		minor, _ := strconv.Atoi(m[2])
		if major < 2 || (major == 2 && minor < 31) {
			remoteVersionErr = fmt.Errorf("gitx: git %d.%d cannot take a credential from the environment; remote refs need git 2.31 or newer", major, minor)
		}
	})
	return remoteVersionErr
}

// remote is a runner for a command that talks to the remote.
func remote(bareDir, remoteURL, token string) (runner, error) {
	if remoteURL == "" || strings.HasPrefix(remoteURL, "-") {
		return runner{}, fmt.Errorf("gitx: invalid remote URL")
	}
	if u, err := url.Parse(remoteURL); err == nil && u.User != nil {
		return runner{}, fmt.Errorf("gitx: the remote URL must not carry credentials")
	}
	env := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.followRedirects", "GIT_CONFIG_VALUE_0=false"}
	if token != "" {
		if err := checkRemoteVersion(); err != nil {
			return runner{}, err
		}
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		env = []string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.followRedirects", "GIT_CONFIG_VALUE_0=false",
			"GIT_CONFIG_KEY_1=http." + remoteURL + ".extraHeader", "GIT_CONFIG_VALUE_1=Authorization: Basic " + basic}
	}
	return runner{dir: bareDir, env: env}, nil
}

// FetchHeads updates the hub's view of the remote's branches (§5.4 Fetch):
// git fetch --no-tags --prune <remote> '+refs/heads/*:refs/remotes/origin/*'.
func FetchHeads(ctx context.Context, bareDir, remoteURL, token string) error {
	if err := ensureBare(ctx, bareDir); err != nil {
		return err
	}
	r, err := remote(bareDir, remoteURL, token)
	if err != nil {
		return err
	}
	_, err = r.git(ctx, "fetch", "--quiet", "--no-tags", "--prune", "--", remoteURL, "+refs/heads/*:"+trackPrefix+"*")
	return err
}

// userBranches lists the remote's user branches as of the last FetchHeads:
// refname → commit, without the hub-owned namespace.
func userBranches(ctx context.Context, bareDir string, filter ...string) ([]string, error) {
	out, err := in(bareDir).out(ctx, append(append([]string{"for-each-ref", "--format=%(refname) %(objectname)"},
		filter...), trackPrefix)...)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		name, _, _ := strings.Cut(l, " ")
		if l == "" || strings.HasPrefix(name, ownedTrack) || name == trackPrefix+"HEAD" {
			continue
		}
		lines = append(lines, l)
	}
	return lines, nil
}

// Reachable reports whether a user branch on the remote contains sha
// (§5.4 RefReachable). Hub-owned branches do not count.
func Reachable(ctx context.Context, bareDir, sha string) (bool, error) {
	if err := checkSHA(sha); err != nil {
		return false, err
	}
	b, err := userBranches(ctx, bareDir, "--contains", sha)
	return len(b) > 0, err
}

// TipBranch returns a user branch whose tip is sha (§5.4 RefTip), the first by
// name, or "" when there is none.
func TipBranch(ctx context.Context, bareDir, sha string) (string, error) {
	if err := checkSHA(sha); err != nil {
		return "", err
	}
	b, err := userBranches(ctx, bareDir, "--points-at", sha)
	if err != nil || len(b) == 0 {
		return "", err
	}
	name, _, _ := strings.Cut(b[0], " ")
	return strings.TrimPrefix(name, trackPrefix), nil
}

func checkOwned(ref string) error {
	if !ownedRe.MatchString(ref) {
		return fmt.Errorf("gitx: %q is not a hub-owned ref", ref)
	}
	return nil
}

// PushCreate creates ref at sha on the remote only if it does not exist
// (--force-with-lease=<ref>:). nil: the remote holds ref at sha. ErrRefLease:
// the ref exists. ErrRefRejected: the remote refused. Anything else is
// ambiguous: the push may have landed (settle with RemoteTip).
func PushCreate(ctx context.Context, bareDir, remoteURL, token, sha, ref string) error {
	if err := checkSHA(sha); err != nil {
		return err
	}
	if err := checkOwned(ref); err != nil {
		return err
	}
	return push(ctx, bareDir, remoteURL, token, ref+":", sha+":"+ref)
}

// DeleteIfAt deletes ref on the remote only while it points at sha
// (--force-with-lease=<ref>:<sha>). nil: deleted. ErrRefLease: absent or at
// another commit. ErrRefRejected: the remote refused. Anything else is
// ambiguous (settle with RemoteTip).
func DeleteIfAt(ctx context.Context, bareDir, remoteURL, token, ref, sha string) error {
	if err := checkSHA(sha); err != nil {
		return err
	}
	if err := checkOwned(ref); err != nil {
		return err
	}
	return push(ctx, bareDir, remoteURL, token, ref+":"+sha, ":"+ref)
}

// push runs one leased push and reads its --porcelain status line: "!" with
// "stale info" is a lease failure, any other "!" a refusal, any other flag a
// success; no status line at all is ambiguous.
func push(ctx context.Context, bareDir, remoteURL, token, lease, spec string) error {
	r, err := remote(bareDir, remoteURL, token)
	if err != nil {
		return err
	}
	out, err := r.gitKeepOut(ctx, "push", "--porcelain", "--force-with-lease="+lease, "--", remoteURL, spec)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ge *gitError
	if err != nil && !errors.As(err, &ge) {
		return err
	}
	for _, l := range strings.Split(string(out), "\n") {
		f := strings.SplitN(l, "\t", 3)
		if len(f) != 3 || len(f[0]) != 1 {
			continue
		}
		switch {
		case f[0] != "!":
			return nil
		case strings.Contains(f[2], "stale info"):
			return fmt.Errorf("%w: %s", ErrRefLease, f[2])
		default:
			return fmt.Errorf("%w: %s", ErrRefRejected, f[2])
		}
	}
	if err == nil {
		err = errors.New("gitx: push reported no status")
	}
	return err
}

// gitKeepOut is runner.git that also returns stdout when git fails: a failed
// push reports its per-ref status there.
func (c runner) gitKeepOut(ctx context.Context, args ...string) ([]byte, error) {
	if err := checkVersion(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0"}, args...)...)
	cmd.Dir, cmd.Env = c.dir, hardenedEnv(c.env, false)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &gitError{args: args, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.Bytes(), nil
}

// RemoteTip asks the remote where ref points (git ls-remote); "" = absent.
func RemoteTip(ctx context.Context, bareDir, remoteURL, token, ref string) (string, error) {
	if err := checkOwned(ref); err != nil {
		return "", err
	}
	r, err := remote(bareDir, remoteURL, token)
	if err != nil {
		return "", err
	}
	out, err := r.out(ctx, "ls-remote", "--", remoteURL, ref)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(out, "\n") {
		if sha, name, ok := strings.Cut(l, "\t"); ok && name == ref {
			return sha, nil
		}
	}
	return "", nil
}

// Blob is one blob the push of a commit would publish.
type Blob struct {
	OID  string
	Path string // the first path rev-list saw it at
	Size int64
}

// Unpublished is what pushing a commit would publish (§5.4 Preflight): the
// objects of rev-list --objects <sha> --not <every user branch on the remote>.
type Unpublished struct {
	Commits   int
	Blobs     []Blob
	BlobBytes int64
	Paths     []string // every path at which a new blob appears: the filename denylist's input
}

// NewObjects lists what pushing sha would publish, as of the last FetchHeads.
// Hub-owned branches do not count as published: they are deleted after
// their run. Contents are read with ReadBlobs, after the caller checked the
// counts against its caps.
func NewObjects(ctx context.Context, bareDir, sha string) (Unpublished, error) {
	var u Unpublished
	if err := checkSHA(sha); err != nil {
		return u, err
	}
	branches, err := userBranches(ctx, bareDir)
	if err != nil {
		return u, err
	}
	revs := sha + "\n"
	for _, b := range branches {
		_, tip, _ := strings.Cut(b, " ")
		revs += "^" + tip + "\n"
	}
	out, err := runner{dir: bareDir, stdin: strings.NewReader(revs)}.git(ctx, "rev-list", "--objects", "--stdin")
	if err != nil {
		return u, err
	}
	paths := map[string]string{}
	var oids []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if oid, p, _ := strings.Cut(l, " "); oid != "" {
			paths[oid] = p
			oids = append(oids, oid)
		}
	}
	if len(oids) == 0 {
		return u, nil // already published
	}
	check, err := runner{dir: bareDir, stdin: strings.NewReader(strings.Join(oids, "\n") + "\n")}.git(ctx,
		"cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize)")
	if err != nil {
		return u, err
	}
	var trees []Blob
	newBlob := map[string]bool{}
	for _, l := range strings.Split(strings.TrimSpace(string(check)), "\n") {
		f := strings.Fields(l)
		if len(f) != 3 {
			return u, fmt.Errorf("gitx: cat-file: unexpected line %q", l)
		}
		size, _ := strconv.ParseInt(f[2], 10, 64)
		switch f[1] {
		case "commit":
			u.Commits++
		case "blob":
			u.Blobs = append(u.Blobs, Blob{OID: f[0], Path: paths[f[0]], Size: size})
			newBlob[f[0]] = true
			u.BlobBytes += size
		case "tree":
			trees = append(trees, Blob{OID: f[0], Path: paths[f[0]], Size: size})
		}
	}
	err = ReadBlobs(ctx, bareDir, trees, func(t Blob, data []byte) error {
		for len(data) > 0 { // "<mode> <name>\0<20-byte id>" per entry (SHA-1 repositories only)
			sp, nul := bytes.IndexByte(data, ' '), bytes.IndexByte(data, 0)
			if sp < 0 || nul < sp || len(data) < nul+21 {
				return fmt.Errorf("gitx: malformed tree %s", t.OID)
			}
			name, oid := string(data[sp+1:nul]), hex.EncodeToString(data[nul+1:nul+21])
			if newBlob[oid] {
				p := name
				if t.Path != "" {
					p = t.Path + "/" + name
				}
				u.Paths = append(u.Paths, p)
			}
			data = data[nul+21:]
		}
		return nil
	})
	return u, err
}

// ReadBlobs streams the contents of the given objects through one
// git cat-file --batch, calling fn for each in order.
func ReadBlobs(ctx context.Context, bareDir string, objs []Blob, fn func(Blob, []byte) error) error {
	if len(objs) == 0 {
		return nil
	}
	if err := checkVersion(); err != nil {
		return err
	}
	var ids strings.Builder
	for _, o := range objs {
		ids.WriteString(o.OID + "\n")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath="+os.DevNull, "cat-file", "--batch")
	cmd.Dir, cmd.Env, cmd.Stdin = bareDir, hardenedEnv(nil, false), strings.NewReader(ids.String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := func() error {
		br := bufio.NewReader(pipe)
		for _, o := range objs {
			head, err := br.ReadString('\n')
			if err != nil {
				return fmt.Errorf("gitx: cat-file: %w", err)
			}
			f := strings.Fields(head)
			if len(f) != 3 || f[0] != o.OID {
				return fmt.Errorf("gitx: cat-file: unexpected header %q", strings.TrimSpace(head))
			}
			size, err := strconv.ParseInt(f[2], 10, 64)
			if err != nil {
				return fmt.Errorf("gitx: cat-file: bad size in %q", strings.TrimSpace(head))
			}
			data := make([]byte, size+1) // content and its trailing newline
			if _, err := io.ReadFull(br, data); err != nil {
				return fmt.Errorf("gitx: cat-file: %w", err)
			}
			if err := fn(o, data[:size]); err != nil {
				return err
			}
		}
		return nil
	}()
	if readErr != nil {
		cancel()
	}
	if err := cmd.Wait(); readErr == nil && err != nil {
		return &gitError{args: []string{"cat-file"}, err: err, stderr: strings.TrimSpace(stderr.String())}
	}
	return readErr
}
