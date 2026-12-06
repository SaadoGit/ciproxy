package workerd

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// verdict is what a hub answer means for the call that got it.
type verdict int

const (
	vOK      verdict = iota // 2xx
	vRetry                  // transport error, 5xx, 401/403/408/429: try again later
	vStale                  // 409: the hub no longer holds this lease for this session
	vRefused                // any other 4xx: retrying cannot help
	vAborted                // the job's context ended first
)

func classify(status int, err error) verdict {
	switch {
	case err != nil:
		return vRetry
	case status >= 200 && status < 300:
		return vOK
	case status == http.StatusConflict:
		return vStale
	case status >= 500, status == http.StatusUnauthorized, status == http.StatusForbidden,
		status == http.StatusRequestTimeout, status == http.StatusTooManyRequests:
		return vRetry
	}
	return vRefused
}

// retry calls try until its verdict is final, waiting with backoff between
// attempts; it gives vAborted when ctx ends.
func retry(ctx context.Context, try func() verdict) verdict {
	for n := 1; ; n++ {
		v := try()
		if v != vRetry {
			return v
		}
		if !sleep(ctx, backoff(n)) {
			return vAborted
		}
	}
}

func (w *worker) currentBase() *url.URL {
	w.baseMu.RLock()
	defer w.baseMu.RUnlock()
	return w.bases[w.activeIdx]
}

func (w *worker) flipBase() string {
	w.baseMu.Lock()
	defer w.baseMu.Unlock()
	w.activeIdx = (w.activeIdx + 1) % len(w.bases)
	return w.bases[w.activeIdx].String()
}

// open starts a request to the hub. elems is the path below the hub URL; the
// session, when set, goes in X-Ciproxy-Session (the lease routes). The token
// travels only in the Authorization header.
func (w *worker) open(ctx context.Context, method string, elems []string, q url.Values, session int64,
	body io.Reader, ctype string) (*http.Response, error) {
	base := w.currentBase()
	u := *base
	u.Path, u.RawPath = "/"+path.Join(append([]string{base.Path}, elems...)...), ""
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+w.opt.Token)
	if session > 0 {
		req.Header.Set(wire.HeaderSession, strconv.FormatInt(session, 10))
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	return w.hc.Do(req)
}

// do is open for answers that are read whole and small. timeout 0 = none but ctx.
func (w *worker) do(ctx context.Context, method string, elems []string, q url.Values, session int64,
	body io.Reader, ctype string, timeout time.Duration) (int, []byte, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	resp, err := w.open(ctx, method, elems, q, session, body, ctype)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	return resp.StatusCode, data, err
}
