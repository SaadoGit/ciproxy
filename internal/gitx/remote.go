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
	"time"

	"github.com/SaadoGit/ciproxy/internal/contain"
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
	// ErrRemoteSetup: the remote cannot be used as configured (a URL git must
	// not see, a git too old to take the credential from the environment).
	// Retrying cannot help.
	ErrRemoteSetup = errors.New("gitx: the remote cannot be used as configured")
	// ErrRemoteAuth: the remote refused the credential. Retrying cannot help.
	ErrRemoteAuth = errors.New("gitx: the remote refused the credential")
	// ErrRemoteTimeout: the remote did not answer within RemoteTimeout.
	ErrRemoteTimeout = errors.New("gitx: the remote did not answer in time")

	// RemoteTimeout bounds every git command that talks to the remote; a
	// variable so tests can shrink it.
	RemoteTimeout = 3 * time.Minute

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
			remoteVersionErr = fmt.Errorf("%w: git %d.%d cannot take a credential from the environment; remote refs need git 2.31 or newer",
				ErrRemoteSetup, major, minor)
		}
	})
	return remoteVersionErr
}

// remote is a runner for a command that talks to the remote. Its config
// rides GIT_CONFIG_*: no redirects, an abort when the transfer stalls below
// 1000 B/s for 60s, and the credential header scoped to the remote URL.
func remote(bareDir, remoteURL, token string) (runner, error) {
	if remoteURL == "" || strings.HasPrefix(remoteURL, "-") {
		return runner{}, fmt.Errorf("%w: invalid remote URL", ErrRemoteSetup)
	}
	if u, err := url.Parse(remoteURL); err == nil && u.User != nil {
		return runner{}, fmt.Errorf("%w: the remote URL must not carry credentials", ErrRemoteSetup)
	}
	cfg := [][2]string{{"http.followRedirects", "false"}, {"http.lowSpeedLimit", "1000"}, {"http.lowSpeedTime", "60"}}
	if token != "" {
		if err := checkRemoteVersion(); err != nil {
			return runner{}, err
		}
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		cfg = append(cfg, [2]string{"http." + remoteURL + ".extraHeader", "Authorization: Basic " + basic})
	}
	env := []string{"GIT_CONFIG_COUNT=" + strconv.Itoa(len(cfg))}
	for i, kv := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return runner{dir: bareDir, env: env}, nil
}

// talk runs one git command against the remote, bounded by RemoteTimeout. It
// keeps stdout when git fails (a failed push reports its per-ref status
// there) and classifies a refused credential (ErrRemoteAuth) and a timeout
// (ErrRemoteTimeout).
//
// git runs contained (a process group on Unix, a Job Object on Windows), and
// a timeout or a cancel kills the whole tree: git leaves the network to a
// transport helper (git-remote-http), which killing git alone would leave
// running, holding the repository (on Windows, against removal too) until its
// own low-speed limit ends it. When talk returns, nothing of the tree runs.
func (c runner) talk(ctx context.Context, args ...string) ([]byte, error) {
	if err := checkVersion(); err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, RemoteTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	p, err := contain.Start(contain.Cmd{Path: "git",
		Args: append([]string{"git", "-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0"}, args...),
		Dir:  c.dir, Env: hardenedEnv(c.env, false), Output: &stdout, Stderr: &stderr})
	if err != nil {
		return nil, fmt.Errorf("gitx: git %s: %w", args[0], err)
	}
	stop := context.AfterFunc(tctx, func() { _ = p.Fence() })
	exit, err := p.Wait()
	stop()
	switch {
	case err == nil && exit.Code == 0:
		return stdout.Bytes(), nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case tctx.Err() != nil:
		return stdout.Bytes(), fmt.Errorf("%w: git %s gave no answer within %s", ErrRemoteTimeout, args[0], RemoteTimeout)
	case err == nil:
		err = fmt.Errorf("exit status %d", exit.Code)
	}
	ge := &gitError{args: args, err: err, stderr: strings.TrimSpace(stderr.String())}
	if authRefused(ge.stderr) {
		return stdout.Bytes(), fmt.Errorf("%w: %w", ErrRemoteAuth, ge)
	}
	return stdout.Bytes(), ge
}

// authRefused recognises git's messages for a credential the remote refused
// or a request that needed one (prompts are off).
func authRefused(stderr string) bool {
	for _, s := range []string{"Authentication failed", "could not read Username", "could not read Password",
		"The requested URL returned error: 401", "The requested URL returned error: 403"} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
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
	_, err = r.talk(ctx, "fetch", "--quiet", "--no-tags", "--prune", "--", remoteURL, "+refs/heads/*:"+trackPrefix+"*")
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

// push runs one leased push and reads its --porcelain status line; no status
// line at all is ambiguous.
func push(ctx context.Context, bareDir, remoteURL, token, lease, spec string) error {
	r, err := remote(bareDir, remoteURL, token)
	if err != nil {
		return err
	}
	out, err := r.talk(ctx, "push", "--porcelain", "--force-with-lease="+lease, "--", remoteURL, spec)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ge *gitError
	if err != nil && (!errors.As(err, &ge) || errors.Is(err, ErrRemoteAuth)) {
		return err
	}
	for _, l := range strings.Split(string(out), "\n") {
		if f := strings.SplitN(l, "\t", 3); len(f) == 3 && len(f[0]) == 1 {
			return pushStatus(f[0], f[2])
		}
	}
	if err == nil {
		err = errors.New("gitx: push reported no status")
	}
	return err
}

// pushStatus reads one --porcelain status: "!" with "stale info" is a lease
// failure; "!" for a lock the remote could not take, or a remote that
// reported no status, is transient (ambiguous: it may yet have landed); any
// other "!" is a refusal; any other flag is a success.
func pushStatus(flag, summary string) error {
	switch {
	case flag != "!":
		return nil
	case strings.Contains(summary, "stale info"):
		return fmt.Errorf("%w: %s", ErrRefLease, summary)
	case strings.Contains(summary, "failed to lock"), strings.HasPrefix(summary, "[remote failure]"):
		return fmt.Errorf("gitx: transient push failure: %s", summary)
	}
	return fmt.Errorf("%w: %s", ErrRefRejected, summary)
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
	out, err := r.talk(ctx, "ls-remote", "--", remoteURL, ref)
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if sha, name, ok := strings.Cut(l, "\t"); ok && name == ref {
			return sha, nil
		}
	}
	return "", nil
}

// unpublishedRevs is rev-list --stdin input for "sha, not on any user branch".
func unpublishedRevs(ctx context.Context, bareDir, sha string) (string, error) {
	if err := checkSHA(sha); err != nil {
		return "", err
	}
	branches, err := userBranches(ctx, bareDir)
	if err != nil {
		return "", err
	}
	revs := sha + "\n"
	for _, b := range branches {
		_, tip, _ := strings.Cut(b, " ")
		revs += "^" + tip + "\n"
	}
	return revs, nil
}

// CountUnpublished counts the commits pushing sha would publish, as of the
// last FetchHeads, without walking any tree (the preflight's commit cap).
func CountUnpublished(ctx context.Context, bareDir, sha string) (int, error) {
	revs, err := unpublishedRevs(ctx, bareDir, sha)
	if err != nil {
		return 0, err
	}
	out, err := runner{dir: bareDir, stdin: strings.NewReader(revs)}.out(ctx, "rev-list", "--count", "--stdin")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// Commit is one unpublished commit and its full message.
type Commit struct {
	SHA     string
	Message string
}

// UnpublishedCommits lists the commits pushing sha would publish, with their
// messages, newest first. The caller caps the count first (CountUnpublished).
func UnpublishedCommits(ctx context.Context, bareDir, sha string) ([]Commit, error) {
	revs, err := unpublishedRevs(ctx, bareDir, sha)
	if err != nil {
		return nil, err
	}
	out, err := runner{dir: bareDir, stdin: strings.NewReader(revs)}.git(ctx, "log", "-z", "--format=%H%n%B", "--stdin")
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for _, e := range strings.Split(string(out), "\x00") {
		if h, msg, ok := strings.Cut(e, "\n"); ok && shaRe.MatchString(h) {
			commits = append(commits, Commit{SHA: h, Message: msg})
		}
	}
	return commits, nil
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
	revs, err := unpublishedRevs(ctx, bareDir, sha)
	if err != nil {
		return u, err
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
