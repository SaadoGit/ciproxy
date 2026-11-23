package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// HTTPClient is the HTTP client every hosted adapter uses (DESIGN §6.2, I8).
// It holds the credential of one provider and attaches it only to requests
// whose scheme, host and port equal the provider's API origin. It follows
// redirects itself, so a redirect that leaves the origin (a log or artifact
// blob) never carries the credential, and Download fetches signed URLs with no
// credential path at all. Errors are provider.Error values whose text holds
// neither the credential nor a signed URL's path or query.
type HTTPClient struct {
	// Timeout bounds one API request, response body included. Zero is 30s.
	Timeout time.Duration
	// DownloadTimeout bounds one Download, body included. Zero is 15m.
	DownloadTimeout time.Duration
	// Now is the clock of rate-limit reset headers. Nil is time.Now.
	Now func() time.Time
	// Transport is the round tripper. NewHTTPClient sets a private one.
	Transport http.RoundTripper

	base       *url.URL
	credential func(http.Header) error
}

const (
	maxRedirects  = 5
	maxErrorBody  = 1 << 10
	maxJSONBody   = 16 << 20
	redactedValue = "***"
)

// NewHTTPClient returns a client for the API at baseURL (scheme, host, port,
// and an optional path prefix such as GitHub Enterprise's /api/v3). setCredential
// adds the provider's credential headers to the header it is given, or fails;
// it is called for each request sent to the API origin and never for another.
func NewHTTPClient(baseURL string, setCredential func(http.Header) error) (*HTTPClient, error) {
	base, err := url.Parse(baseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" || base.User != nil {
		return nil, errors.New("provider: API base URL must be http(s)://host[:port][/prefix] without credentials")
	}
	if setCredential == nil {
		return nil, errors.New("provider: API client needs a credential setter")
	}
	base.RawQuery, base.Fragment = "", ""
	return &HTTPClient{base: base, credential: setCredential, Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		MaxIdleConns:        10,
		ForceAttemptHTTP2:   true,
	}}, nil
}

// NewRequest builds a request for ref: a path relative to the API base URL
// (query allowed), or an absolute URL such as a run_url the vendor returned.
// body may be nil; it is kept so a 307 or 308 can resend it.
func (c *HTTPClient) NewRequest(ctx context.Context, method, ref string, body []byte) (*http.Request, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return nil, fmt.Errorf("provider: bad request path: %w", err)
	}
	if !u.IsAbs() {
		rel := u
		u = &url.URL{Scheme: c.base.Scheme, Host: c.base.Host, Path: strings.TrimRight(c.base.Path, "/") + "/" + strings.TrimLeft(rel.Path, "/"), RawQuery: rel.RawQuery}
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	return http.NewRequestWithContext(ctx, method, u.String(), rd)
}

// NewJSONRequest is NewRequest with in marshaled as the JSON body (nil sends
// none) and JSON headers set.
func (c *HTTPClient) NewJSONRequest(ctx context.Context, method, ref string, in any) (*http.Request, error) {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, fmt.Errorf("provider: encode request: %w", err)
		}
	}
	req, err := c.NewRequest(ctx, method, ref, body)
	if err == nil {
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	return req, err
}

// Do sends req with the credential if (and on each hop only if) the hop's
// origin is the API origin. Any credential header the caller put on req is
// dropped: the setter is the only source. A status of 400 or more is an
// *Error (its Err is a *StatusError); anything below, 304 included, is
// returned and its body is the caller's to close.
func (c *HTTPClient) Do(req *http.Request) (*http.Response, error) {
	return c.send(req, c.Timeout, 30*time.Second, true)
}

// Download fetches a signed URL the vendor handed out, following redirects,
// with no credential: this client path has none to attach. The URL is never
// echoed in an error.
func (c *HTTPClient) Download(ctx context.Context, signedURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signedURL, nil)
	if err != nil {
		return nil, &Error{Class: ClassInvalid, Definite: true, Err: errors.New("download: not a valid URL")}
	}
	return c.send(req, c.DownloadTimeout, 15*time.Minute, false)
}

// DoJSON is Do plus a decoded body: a 2xx with a body is unmarshaled into out
// (nil skips it), and the status and headers (ETag, rate limits) are returned.
// A 304 and a 204 decode nothing.
func (c *HTTPClient) DoJSON(req *http.Request, out any) (int, http.Header, error) {
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if out == nil || resp.StatusCode < 200 || resp.StatusCode > 299 || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, resp.Header, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBody+1))
	if err != nil {
		return resp.StatusCode, resp.Header, c.transport(req.Method, req.URL, true, err)
	}
	if len(data) > maxJSONBody {
		return resp.StatusCode, resp.Header, &Error{Class: ClassTransient, Err: errors.New("response body too large")}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return resp.StatusCode, resp.Header, &Error{Class: ClassTransient, Err: fmt.Errorf("decode response: %w", err)}
	}
	return resp.StatusCode, resp.Header, nil
}

func (c *HTTPClient) send(req *http.Request, timeout, dflt time.Duration, api bool) (*http.Response, error) {
	if timeout <= 0 {
		timeout = dflt
	}
	hc := &http.Client{Transport: c.Transport, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if req.Body != nil && req.GetBody == nil {
		return nil, &Error{Class: ClassInvalid, Definite: true, Err: errors.New("request body is not replayable")}
	}
	hdr := req.Header.Clone()
	if hdr == nil {
		hdr = http.Header{}
	}
	for name := range c.credentialHeaders() {
		hdr.Del(name)
	}
	method, u := req.Method, *req.URL
	for hop := 0; ; hop++ {
		u.User, u.Fragment = nil, ""
		onOrigin := api && c.onOrigin(&u)
		r, err := http.NewRequestWithContext(req.Context(), method, u.String(), nil)
		if err != nil {
			return nil, &Error{Class: ClassInvalid, Definite: true, Err: errors.New("not a valid URL")}
		}
		r.Header = hdr.Clone()
		if method != http.MethodGet && method != http.MethodHead && req.GetBody != nil {
			if r.Body, err = req.GetBody(); err != nil {
				return nil, &Error{Class: ClassInvalid, Definite: true, Err: fmt.Errorf("request body: %w", err)}
			}
			r.GetBody, r.ContentLength = req.GetBody, req.ContentLength
		}
		if onOrigin {
			if err := c.credential(r.Header); err != nil {
				return nil, &Error{Class: ClassAuth, Definite: true, Err: fmt.Errorf("credential: %s", c.scrub(err.Error()))}
			}
		}
		resp, err := hc.Do(r)
		if err != nil {
			return nil, c.transport(method, &u, onOrigin, err)
		}
		if resp.StatusCode >= 400 {
			defer resp.Body.Close()
			return nil, c.statusError(method, &u, onOrigin, resp)
		}
		loc := resp.Header.Get("Location")
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
		default:
			return resp, nil
		}
		resp.Body.Close()
		next, err := u.Parse(loc)
		if loc == "" || err != nil || (next.Scheme != "http" && next.Scheme != "https") {
			return nil, &Error{Class: ClassTransient, Err: fmt.Errorf("%s %s: redirect without a usable Location", method, c.target(&u, onOrigin))}
		}
		if hop == maxRedirects {
			return nil, &Error{Class: ClassTransient, Err: fmt.Errorf("%s %s: more than %d redirects", method, c.target(&u, onOrigin), maxRedirects)}
		}
		if resp.StatusCode != 307 && resp.StatusCode != 308 && method != http.MethodGet && method != http.MethodHead {
			method = http.MethodGet // and the body is not resent: see the GetBody condition above
			hdr.Del("Content-Type")
			hdr.Del("Content-Length")
		}
		u = *next
	}
}

// onOrigin reports whether u has the API origin's scheme, host and port.
func (c *HTTPClient) onOrigin(u *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return u.Scheme == c.base.Scheme && strings.EqualFold(u.Hostname(), c.base.Hostname()) && port(u) == port(c.base)
}

// credentialHeaders names every header that can carry a credential: the usual
// ones and whatever the setter adds.
func (c *HTTPClient) credentialHeaders() map[string]bool {
	names := map[string]bool{"Authorization": true, "Proxy-Authorization": true, "X-Auth-Token": true, "Cookie": true}
	probe := http.Header{}
	_ = c.credential(probe)
	for name := range probe {
		names[name] = true
	}
	return names
}

// scrub masks every credential value the setter produces (and the part after
// the scheme word, as in "Bearer <token>") in text bound for an error.
func (c *HTTPClient) scrub(s string) string {
	probe := http.Header{}
	if c.credential(probe) != nil {
		return s
	}
	for _, values := range probe {
		for _, v := range values {
			if _, tok, ok := strings.Cut(v, " "); ok && tok != "" {
				s = strings.ReplaceAll(s, tok, redactedValue)
			}
			if v != "" {
				s = strings.ReplaceAll(s, v, redactedValue)
			}
		}
	}
	return s
}

// target describes u for an error: never a query, a fragment or userinfo, and
// off the API origin never the path either (a signed URL may carry its token
// there).
func (c *HTTPClient) target(u *url.URL, onOrigin bool) string {
	if onOrigin {
		return u.Scheme + "://" + u.Host + u.EscapedPath()
	}
	return u.Scheme + "://" + u.Host + "/..."
}

// StatusError is the Err of an *Error produced by an HTTP status of 400 or
// more. Adapters read Status through errors.As (a 422 on a commit status is
// skipped, a 404 on a run may be ErrNotFound).
type StatusError struct {
	Status  int
	Method  string
	Target  string // scheme://host and, on the API origin, the path
	Message string // the start of the vendor's body, credential masked
}

// Error never includes a query string.
func (e *StatusError) Error() string {
	s := fmt.Sprintf("%s %s: %d %s", e.Method, e.Target, e.Status, http.StatusText(e.Status))
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

func (c *HTTPClient) statusError(method string, u *url.URL, onOrigin bool, resp *http.Response) *Error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	msg := c.scrub(strings.Join(strings.Fields(string(snippet)), " "))
	if !onOrigin {
		msg = "" // a signed URL's host may echo its own URL in the body
	} else if u.RawQuery != "" {
		msg = strings.ReplaceAll(msg, u.RawQuery, redactedValue) // a vendor that echoes the request line
	}
	e := &Error{Class: ClassInvalid, Definite: true,
		Err: &StatusError{Status: resp.StatusCode, Method: method, Target: c.target(u, onOrigin), Message: msg}}
	h := resp.Header
	switch s := resp.StatusCode; {
	case s == http.StatusTooManyRequests,
		s == http.StatusForbidden && (h.Get("X-RateLimit-Remaining") == "0" || h.Get("Retry-After") != ""):
		e.Class, e.RetryAfter = ClassRateLimit, c.retryAfter(h)
	case (s == http.StatusUnauthorized || s == http.StatusForbidden) && onOrigin:
		e.Class = ClassAuth // off the origin no credential was sent: an expired signed URL is no verdict on ours
	case s >= 500:
		e.Class, e.Definite = ClassTransient, false
	}
	return e
}

// retryAfter reads Retry-After (seconds or an HTTP date), else the reset
// header (unix seconds). Zero means the vendor gave no wait; a wait already
// over is one second.
func (c *HTTPClient) retryAfter(h http.Header) time.Duration {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	var d time.Duration
	switch v := strings.TrimSpace(h.Get("Retry-After")); {
	case v != "":
		if secs, err := strconv.Atoi(v); err == nil {
			d = time.Duration(secs) * time.Second
		} else if at, err := http.ParseTime(v); err == nil {
			d = at.Sub(now)
		} else {
			return 0
		}
	default:
		secs, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64)
		if err != nil {
			return 0
		}
		d = time.Unix(secs, 0).Sub(now)
	}
	return max(d, time.Second)
}

// transport classifies a failure with no usable response. A refused
// connection or an unknown host means nothing was sent (Definite); a timeout
// or a reset may have happened after the vendor read the request.
func (c *HTTPClient) transport(method string, u *url.URL, onOrigin bool, err error) *Error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // url.Error would print the full URL, query included
	}
	var errno syscall.Errno
	var dns *net.DNSError
	const wsaeconnrefused = syscall.Errno(10061) // Windows spelling of ECONNREFUSED
	definite := errors.Is(err, syscall.ECONNREFUSED) || (errors.As(err, &errno) && errno == wsaeconnrefused) ||
		(errors.As(err, &dns) && dns.IsNotFound)
	return &Error{Class: ClassTransient, Definite: definite,
		Err: fmt.Errorf("%s %s: %w", method, c.target(u, onOrigin), scrubbed{err, c.scrub(err.Error())})}
}

// scrubbed keeps err's identity for errors.Is while printing masked text.
type scrubbed struct {
	err  error
	text string
}

func (s scrubbed) Error() string { return s.text }
func (s scrubbed) Unwrap() error { return s.err }
