package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SaadoGit/ciproxy/internal/config"
	"github.com/SaadoGit/ciproxy/internal/wire"
)

// The HTTP client of run, status, cancel and providers (DESIGN §5.1). Every
// call it makes is idempotent (a submission is keyed by submission_id, a bundle
// upload and a cancel can be repeated, usage sets an absolute value), so one
// rule serves all of them: a transport failure or `503 unavailable` (the hub is
// stopping, C1-7) is retried with backoff for retryWindow, then the hub counts
// as unreachable (exit 69).

// Retry pacing. Variables, not constants, so tests can shrink them.
var (
	retryWindow = 20 * time.Second
	retryFirst  = 250 * time.Millisecond
	retryMax    = 2 * time.Second
)

const (
	defaultHubURL = "http://127.0.0.1:7878"
	callTimeout   = 30 * time.Second
	pollTimeout   = wire.MaxHold + 20*time.Second // a held request plus margin
)

// Exit codes (DESIGN §1).
const (
	exitOK          = 0
	exitFailed      = 1   // a failed group, or a job that cannot report its own code
	exitUsage       = 64  // usage, manifest, or a configuration the client cannot use
	exitUnreachable = 69  // hub unreachable
	exitInfra       = 70  // infrastructure: errored, outcome unknown, artifact not retrievable
	exitNoProvider  = 75  // no eligible provider within queue_timeout
	exitCanceled    = 79  // canceled or superseded
	exitInterrupted = 130 // interrupted
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`) // a job or group name
var idRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)         // a run ID

type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return &usageError{fmt.Sprintf(format, a...)} }

// errSuperseded is a `409 stale` on the bundle upload: the run was superseded
// or ended while pending (reconciliation §7, Client M2).
var errSuperseded = errors.New("the run was superseded or ended before its source was uploaded")

type unreachableError struct {
	url string
	err error
}

func (e *unreachableError) Error() string {
	return fmt.Sprintf("hub %s is unreachable: %v", e.url, e.err)
}
func (e *unreachableError) Unwrap() error { return e.err }

// hubError is a non-2xx answer carrying a wire.ErrorBody.
type hubError struct {
	Status  int
	Code    wire.ErrorCode
	Message string
}

func (e *hubError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("hub answered %d %s", e.Status, e.Code)
	}
	return fmt.Sprintf("hub answered %d %s: %s", e.Status, e.Code, e.Message)
}

// codeFor maps an error to the exit code of DESIGN §1.
func codeFor(err error) int {
	var ue *usageError
	var un *unreachableError
	var he *hubError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, context.Canceled):
		return exitInterrupted
	case errors.Is(err, errSuperseded):
		return exitCanceled
	case errors.As(err, &ue):
		return exitUsage
	case errors.As(err, &un):
		return exitUnreachable
	case errors.As(err, &he):
		if he.Status == http.StatusUnauthorized || he.Status == http.StatusNotFound {
			return exitUsage // a wrong token or an unknown run is the caller's to fix
		}
	}
	return exitInfra
}

// fail prints err for command cmd and returns its exit code.
func fail(stderr io.Writer, cmd string, err error) int {
	fmt.Fprintf(stderr, "ciproxy %s: %v\n", cmd, err)
	return codeFor(err)
}

// parseFlags parses args with fs, accepting flags before and after positional
// arguments (`run fast --json`). ok is false when the caller should return code.
func parseFlags(set *flag.FlagSet, args []string) (pos []string, code int, ok bool) {
	for {
		if err := set.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, exitOK, false
			}
			return nil, exitUsage, false
		}
		if set.NArg() == 0 {
			return pos, 0, true
		}
		pos, args = append(pos, set.Arg(0)), set.Args()[1:]
	}
}

type hubClient struct {
	mu     sync.Mutex
	base   *url.URL // primary hub URL
	backup *url.URL // optional standby hub URL (R6-5)
	useBkp bool
	token  string
	http   *http.Client
}

func (c *hubClient) currentBase() *url.URL {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.useBkp && c.backup != nil {
		return c.backup
	}
	return c.base
}

func (c *hubClient) flipBase() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.backup == nil {
		return false
	}
	c.useBkp = !c.useBkp
	return true
}

// loadClient builds the client from the `client:` block of the config home,
// with CIPROXY_HUB_URL, CIPROXY_BACKUP_HUB_URL and CIPROXY_TOKEN overriding it
// (§2.2, R6-5). Without a config file the environment alone is enough.
func loadClient() (*hubClient, error) {
	home := config.Home()
	cfg, err := config.Load(filepath.Join(home, "config.yaml"))
	var hubURL, backupURL, token, ca string
	switch {
	case errors.Is(err, fs.ErrNotExist):
		hubURL = envOr("CIPROXY_HUB_URL", defaultHubURL)
		backupURL = os.Getenv("CIPROXY_BACKUP_HUB_URL")
		if token = strings.TrimSpace(os.Getenv("CIPROXY_TOKEN")); token == "" {
			return nil, usagef("no client token: set CIPROXY_TOKEN, or run `ciproxy init --local` (looked for %s)", filepath.Join(home, "config.yaml"))
		}
	case err != nil:
		return nil, usagef("%v", err)
	default:
		if cfg.Client.Token == "" {
			return nil, usagef("client.token is not set in %s and CIPROXY_TOKEN is empty", filepath.Join(home, "config.yaml"))
		}
		if token, err = cfg.Resolve(cfg.Client.Token); err != nil { // never carries the value
			return nil, usagef("client.token: %v", err)
		}
		hubURL, backupURL, ca = cfg.Client.Hub, cfg.Client.BackupHub, cfg.Client.CA
		if ca != "" && !filepath.IsAbs(ca) {
			ca = filepath.Join(home, ca)
		}
	}
	return newHubClientWithBackup(hubURL, backupURL, token, ca)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func newHubClient(hubURL, token, caFile string) (*hubClient, error) {
	return newHubClientWithBackup(hubURL, "", token, caFile)
}

func newHubClientWithBackup(hubURL, backupURL, token, caFile string) (*hubClient, error) {
	u, err := url.Parse(hubURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, usagef("hub URL %q: want an http:// or https:// URL", hubURL)
	}
	var backup *url.URL
	if backupURL != "" {
		bu, err := url.Parse(backupURL)
		if err != nil || (bu.Scheme != "http" && bu.Scheme != "https") || bu.Host == "" {
			return nil, usagef("backup hub URL %q: want an http:// or https:// URL", backupURL)
		}
		if bu.String() != u.String() {
			backup = bu
		}
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 10 * time.Second}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, usagef("client.ca: %v", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, usagef("client.ca: %s holds no PEM certificate", caFile)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &hubClient{base: u, backup: backup, token: token, http: &http.Client{
		Transport: tr,
		// The hub never redirects; following one would send the token elsewhere (I8).
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// call describes one request. body, when set, is called for every attempt so a
// retry can start the upload again.
type call struct {
	method, path string
	query        url.Values
	body         func() (io.ReadCloser, int64, error)
	jsonBody     any
	timeout      time.Duration // 0 = none (uploads, downloads)
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// do sends cl and returns the 2xx response; the caller closes its body.
func (c *hubClient) do(ctx context.Context, cl call) (*http.Response, error) {
	deadline := time.Now().Add(retryWindow)
	delay := retryFirst
	flipped := false
	for {
		resp, err := c.once(ctx, cl)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !retryable(err) {
			return nil, err
		}
		if c.flipBase() && !flipped {
			flipped = true
			continue // try the backup hub immediately without waiting
		}
		flipped = false
		if time.Now().Add(delay).After(deadline) {
			return nil, &unreachableError{url: c.currentBase().String(), err: err}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, retryMax)
	}
}

// retryable: the hub did not process the request (transport failure, or it is
// stopping). A certificate problem will not heal by waiting.
func retryable(err error) bool {
	var he *hubError
	if errors.As(err, &he) {
		return he.Status == http.StatusServiceUnavailable && he.Code == wire.CodeUnavailable
	}
	var cv *tls.CertificateVerificationError
	return !errors.As(err, &cv)
}

func (c *hubClient) once(ctx context.Context, cl call) (*http.Response, error) {
	base := c.currentBase()
	u := *base
	u.Path = strings.TrimRight(base.Path, "/") + cl.path
	u.RawQuery = cl.query.Encode()
	rctx, cancel := ctx, context.CancelFunc(func() {})
	if cl.timeout > 0 {
		rctx, cancel = context.WithTimeout(ctx, cl.timeout)
	}
	req, err := http.NewRequestWithContext(rctx, cl.method, u.String(), nil)
	if err != nil {
		cancel()
		return nil, err
	}
	switch {
	case cl.body != nil:
		rc, n, err := cl.body()
		if err != nil {
			cancel()
			return nil, err
		}
		req.Body, req.ContentLength = rc, n
	case cl.jsonBody != nil:
		b, err := json.Marshal(cl.jsonBody)
		if err != nil {
			cancel()
			return nil, err
		}
		req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		he := decodeError(resp)
		_ = resp.Body.Close()
		cancel()
		return nil, he
	}
	resp.Body = cancelBody{resp.Body, cancel}
	return resp, nil
}

func decodeError(resp *http.Response) *hubError {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	he := &hubError{Status: resp.StatusCode}
	var eb wire.ErrorBody
	if json.Unmarshal(data, &eb) == nil && eb.Code != "" {
		he.Code, he.Message = eb.Code, eb.Message
	} else {
		he.Message = strings.TrimSpace(string(data))
	}
	return he
}

// callJSON sends cl and decodes the JSON answer into out (nil = ignore it).
func (c *hubClient) callJSON(ctx context.Context, cl call, out any) error {
	if cl.timeout == 0 {
		cl.timeout = callTimeout
	}
	resp, err := c.do(ctx, cl)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode the hub's answer to %s %s: %w", cl.method, cl.path, err)
	}
	return nil
}

// ---- routes (§5.1) ----------------------------------------------------------

func (c *hubClient) submit(ctx context.Context, in wire.SubmitRequest) (wire.SubmitResponse, error) {
	var out wire.SubmitResponse
	err := c.callJSON(ctx, call{method: "POST", path: "/v1/runs", jsonBody: in}, &out)
	return out, err
}

// putBundle uploads the bundle file at path. A 409 need_full or stale comes
// back as a *hubError for the caller to act on.
func (c *hubClient) putBundle(ctx context.Context, runID, path string) error {
	body := func() (io.ReadCloser, int64, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, 0, err
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		return f, st.Size(), nil
	}
	resp, err := c.do(ctx, call{method: "PUT", path: "/v1/runs/" + runID + "/bundle", body: body})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// run reads the run view; wait >= 0 holds the call until the version differs
// from wait, at most wire.MaxHold.
func (c *hubClient) run(ctx context.Context, id string, wait int64) (wire.Run, error) {
	cl := call{method: "GET", path: "/v1/runs/" + id, timeout: callTimeout}
	if wait >= 0 {
		cl.query, cl.timeout = url.Values{"wait": {strconv.FormatInt(wait, 10)}}, pollTimeout
	}
	var out wire.Run
	err := c.callJSON(ctx, cl, &out)
	return out, err
}

func (c *hubClient) cancel(ctx context.Context, id string) (wire.Run, error) {
	var out wire.Run
	err := c.callJSON(ctx, call{method: "POST", path: "/v1/runs/" + id + "/cancel"}, &out)
	return out, err
}

func (c *hubClient) status(ctx context.Context) (wire.Status, error) {
	var out wire.Status
	err := c.callJSON(ctx, call{method: "GET", path: "/v1/status"}, &out)
	return out, err
}

func (c *hubClient) probe(ctx context.Context, provider string) (wire.ProviderStatus, error) {
	var out wire.ProviderStatus
	// A probe calls the vendor: give the hub more than the usual time.
	err := c.callJSON(ctx, call{method: "POST", path: "/v1/providers/" + provider + "/probe", timeout: 2 * time.Minute}, &out)
	return out, err
}

func (c *hubClient) setUsed(ctx context.Context, provider string, minutes float64) (wire.ProviderStatus, error) {
	var out wire.ProviderStatus
	err := c.callJSON(ctx, call{method: "POST", path: "/v1/providers/" + provider + "/usage", jsonBody: wire.UsageAdjust{UsedMin: minutes}}, &out)
	return out, err
}

func (c *hubClient) power(ctx context.Context, provider, action string) (wire.ProviderStatus, error) {
	var out wire.ProviderStatus
	err := c.callJSON(ctx, call{method: "POST", path: "/v1/providers/" + provider + "/power", jsonBody: wire.PowerRequest{Action: action}, timeout: 2 * time.Minute}, &out)
	return out, err
}

func (c *hubClient) setDisabled(ctx context.Context, provider string, disabled bool) (wire.ProviderStatus, error) {
	var out wire.ProviderStatus
	err := c.callJSON(ctx, call{method: "POST", path: "/v1/providers/" + url.PathEscape(provider) + "/disabled", jsonBody: wire.ProviderDisabledRequest{Disabled: disabled}}, &out)
	return out, err
}

func (c *hubClient) removeProvider(ctx context.Context, provider string) error {
	resp, err := c.do(ctx, call{method: http.MethodDelete, path: "/v1/providers/" + url.PathEscape(provider), timeout: callTimeout})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}

// logChunk is one answer of the log route (§5.5).
type logChunk struct {
	Data     []byte
	Attempt  string // the attempt these bytes belong to
	Next     int64  // offset to ask for next
	Complete bool   // the attempt's log is complete and Next is its end
	Latest   string // the leg's latest attempt
}

// log reads public log bytes of one attempt of a leg from offset; attempt ""
// means the latest. With follow the hub holds the call until bytes exist.
func (c *hubClient) log(ctx context.Context, runID, job, attempt string, offset int64, follow bool) (logChunk, error) {
	q := url.Values{"offset": {strconv.FormatInt(offset, 10)}}
	if attempt != "" {
		q.Set("attempt", attempt)
	}
	cl := call{method: "GET", path: "/v1/runs/" + runID + "/legs/" + job + "/log", query: q, timeout: callTimeout}
	if follow {
		q.Set("follow", "1")
		cl.timeout = pollTimeout
	}
	resp, err := c.do(ctx, cl)
	if err != nil {
		return logChunk{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return logChunk{}, err
	}
	next, err := strconv.ParseInt(resp.Header.Get(wire.HeaderNextOffset), 10, 64)
	if err != nil || next != offset+int64(len(data)) {
		return logChunk{}, fmt.Errorf("the hub's log answer has a bad %s header", wire.HeaderNextOffset)
	}
	return logChunk{Data: data, Attempt: resp.Header.Get(wire.HeaderAttempt), Next: next,
		Complete: resp.Header.Get(wire.HeaderComplete) == "true", Latest: resp.Header.Get(wire.HeaderLatestAttempt)}, nil
}

func (c *hubClient) artifacts(ctx context.Context, runID, job string) (wire.ArtifactList, error) {
	var out wire.ArtifactList
	err := c.callJSON(ctx, call{method: "GET", path: "/v1/runs/" + runID + "/legs/" + job + "/artifacts"}, &out)
	return out, err
}

// artifact streams one artifact (slash-separated path) into w.
func (c *hubClient) artifact(ctx context.Context, runID, job, path string, w io.Writer) error {
	resp, err := c.do(ctx, call{method: "GET", path: "/v1/runs/" + runID + "/legs/" + job + "/artifacts/" + path})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(w, resp.Body)
	return err
}
