package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testToken = "tok-secret-123"
	testSig   = "SIGSECRET789"
)

// setCredential is a provider that authenticates with three headers, one of
// them unusual: the client must treat all of them as credentials.
func setCredential(h http.Header) error {
	h.Set("Authorization", "Bearer "+testToken)
	h.Set("X-Auth-Token", testToken)
	h.Set("X-Custom-Cred", "custom-"+testToken)
	return nil
}

func hasCredential(h http.Header) bool {
	for _, name := range []string{"Authorization", "X-Auth-Token", "X-Custom-Cred", "Cookie", "Proxy-Authorization"} {
		if h.Get(name) != "" {
			return true
		}
	}
	return false
}

// seen records the last request each path of a test server received.
type seen struct {
	mu   sync.Mutex
	last map[string]seenReq
}

type seenReq struct {
	method, body string
	hdr          http.Header
}

func (s *seen) record(r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		s.last = map[string]seenReq{}
	}
	s.last[r.URL.Path] = seenReq{r.Method, string(b), r.Header.Clone()}
}

func (s *seen) get(t *testing.T, path string) seenReq {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.last[path]
	if !ok {
		t.Fatalf("no request reached %s", path)
	}
	return r
}

func newClient(t *testing.T, base string) *HTTPClient {
	t.Helper()
	c, err := NewHTTPClient(base, setCredential)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func get(t *testing.T, c *HTTPClient, ref string) (*http.Response, error) {
	t.Helper()
	req, err := c.NewRequest(context.Background(), http.MethodGet, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(req)
}

// twoOrigins starts the API origin and a second origin (a blob store) that
// the first redirects to. They differ by port.
func twoOrigins(t *testing.T) (api, blob *httptest.Server, apiSeen, blobSeen *seen) {
	t.Helper()
	apiSeen, blobSeen = &seen{}, &seen{}
	blob = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blobSeen.record(r)
		if r.URL.Path == "/bounce" { // sends the client back to the API origin
			http.Redirect(w, r, api.URL+"/final", http.StatusFound)
			return
		}
		io.WriteString(w, "blob-bytes")
	}))
	t.Cleanup(blob.Close)
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiSeen.record(r)
		switch r.URL.Path {
		case "/off":
			http.Redirect(w, r, blob.URL+"/blob?sig="+testSig, http.StatusFound)
		case "/off307":
			http.Redirect(w, r, blob.URL+"/echo", http.StatusTemporaryRedirect)
		case "/off-and-back":
			http.Redirect(w, r, blob.URL+"/bounce", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/final", http.StatusFound) // relative: same origin
		case "/same307":
			http.Redirect(w, r, "/echo", http.StatusTemporaryRedirect)
		case "/post302":
			http.Redirect(w, r, "/echo", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			io.WriteString(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(api.Close)
	return api, blob, apiSeen, blobSeen
}

func TestHTTP_OffOriginRedirectAndDownloadCarryNoCredential(t *testing.T) {
	api, blob, apiSeen, blobSeen := twoOrigins(t)
	c := newClient(t, api.URL)

	// A request to the API origin carries the credential, and only the
	// setter's: what the caller put on the request is dropped.
	req, _ := c.NewRequest(context.Background(), http.MethodGet, "/final", nil)
	req.Header.Set("Authorization", "Bearer caller-injected")
	req.Header.Set("X-Custom-Cred", "caller-injected")
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	h := apiSeen.get(t, "/final").hdr
	if h.Get("Authorization") != "Bearer "+testToken || h.Get("X-Auth-Token") != testToken || h.Get("X-Custom-Cred") != "custom-"+testToken || h.Get("Accept") != "application/json" {
		t.Errorf("API origin got headers %v", h)
	}

	// The API origin redirects to the second origin: it sees no credential.
	resp, err = get(t, c, "/off")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "blob-bytes" {
		t.Fatalf("redirect not followed to the blob: %q", body)
	}
	if !hasCredential(apiSeen.get(t, "/off").hdr) {
		t.Error("the API request lost its credential")
	}
	if b := blobSeen.get(t, "/blob"); hasCredential(b.hdr) {
		t.Errorf("second origin received a credential: %v", b.hdr)
	}

	// A signed download on the second origin carries none either, and neither
	// does a download that happens to name the API origin.
	resp, err = c.Download(context.Background(), blob.URL+"/signed?sig="+testSig)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hasCredential(blobSeen.get(t, "/signed").hdr) {
		t.Error("Download sent a credential to the second origin")
	}
	resp, err = c.Download(context.Background(), api.URL+"/download")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hasCredential(apiSeen.get(t, "/download").hdr) {
		t.Error("Download sent a credential to the API origin")
	}

	// A same-origin redirect keeps it.
	resp, err = get(t, c, "/same")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if h := apiSeen.get(t, "/final").hdr; h.Get("Authorization") != "Bearer "+testToken || h.Get("X-Custom-Cred") == "" {
		t.Errorf("same-origin redirect target got %v", h)
	}

	// Leaving and coming back: the second origin never sees it, the API origin does again.
	apiSeen.mu.Lock()
	delete(apiSeen.last, "/final")
	apiSeen.mu.Unlock()
	resp, err = get(t, c, "/off-and-back")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if hasCredential(blobSeen.get(t, "/bounce").hdr) {
		t.Error("credential reached the second origin on the way out")
	}
	if apiSeen.get(t, "/final").hdr.Get("Authorization") == "" {
		t.Error("credential was not re-attached when the redirect came back to the API origin")
	}
}

func TestHTTP_RedirectMethodAndBody(t *testing.T) {
	api, _, apiSeen, blobSeen := twoOrigins(t)
	c := newClient(t, api.URL)
	post := func(path string) {
		t.Helper()
		req, err := c.NewJSONRequest(context.Background(), http.MethodPost, path, map[string]string{"a": "b"})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	post("/off307") // 307 keeps method and body, still without credential
	if r := blobSeen.get(t, "/echo"); r.method != "POST" || r.body != `{"a":"b"}` || hasCredential(r.hdr) {
		t.Errorf("307 off-origin: %+v", r)
	}
	post("/same307")
	if r := apiSeen.get(t, "/echo"); r.method != "POST" || r.body != `{"a":"b"}` || r.hdr.Get("Authorization") == "" {
		t.Errorf("307 same-origin: %+v", r)
	}
	post("/post302") // 302 turns a POST into a GET without the body
	if r := apiSeen.get(t, "/echo"); r.method != "GET" || r.body != "" || r.hdr.Get("Content-Type") != "" {
		t.Errorf("302: %+v", r)
	}
}

func TestHTTP_TooManyRedirects(t *testing.T) {
	api, _, _, _ := twoOrigins(t)
	_, err := get(t, newClient(t, api.URL), "/loop")
	var pe *Error
	if !errors.As(err, &pe) || pe.Class != ClassTransient || pe.Definite || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("err = %v", err)
	}
}

func TestHTTP_OriginMatching(t *testing.T) {
	c, err := NewHTTPClient("https://api.example.com", setCredential)
	if err != nil {
		t.Fatal(err)
	}
	for ref, want := range map[string]bool{
		"https://api.example.com/x":              true,
		"https://API.EXAMPLE.COM:443/x":          true,
		"https://api.example.com:8443/x":         false,
		"http://api.example.com/x":               false,
		"https://api.example.com.evil.example/x": false,
		"https://example.com/x":                  false,
		"https://api.example.com@evil.example/x": false,
	} {
		u, _ := url.Parse(ref)
		if got := c.onOrigin(u); got != want {
			t.Errorf("onOrigin(%s) = %v, want %v", ref, got, want)
		}
	}
	http80, _ := NewHTTPClient("http://api.example.com", setCredential)
	if u, _ := url.Parse("http://api.example.com:80/x"); !http80.onOrigin(u) {
		t.Error("default port 80 not normalised")
	}
}

func TestHTTP_ConstructionAndRequests(t *testing.T) {
	for _, bad := range []string{"", "api.example.com", "ftp://api.example.com", "https://", "https://user:pw@api.example.com", "https://a b"} {
		if _, err := NewHTTPClient(bad, setCredential); err == nil {
			t.Errorf("NewHTTPClient(%q) accepted", bad)
		}
	}
	if _, err := NewHTTPClient("https://api.example.com", nil); err == nil {
		t.Error("nil credential setter accepted")
	}
	c, _ := NewHTTPClient("https://ghe.example.com/api/v3/", setCredential)
	for ref, want := range map[string]string{
		"/repos/example-org/example-app": "https://ghe.example.com/api/v3/repos/example-org/example-app",
		"runs?per_page=5":                "https://ghe.example.com/api/v3/runs?per_page=5",
		"https://other.example.com/zip":  "https://other.example.com/zip",
	} {
		req, err := c.NewRequest(context.Background(), http.MethodGet, ref, nil)
		if err != nil || req.URL.String() != want {
			t.Errorf("NewRequest(%q) = %v, %v; want %s", ref, req, err, want)
		}
	}
	if _, err := c.Download(context.Background(), "file:///etc/hostname"); err == nil {
		t.Error("Download accepted a file URL")
	}
}

func TestHTTP_DoJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/run":
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			io.WriteString(w, `{"id":42}`)
		case "/none":
			w.WriteHeader(http.StatusNoContent)
		case "/garbage":
			io.WriteString(w, `{"id":`)
		}
	}))
	defer srv.Close()
	c := newClient(t, srv.URL)
	do := func(path, etag string) (int, http.Header, error, struct{ ID int }) {
		var out struct{ ID int }
		req, _ := c.NewJSONRequest(context.Background(), http.MethodGet, path, nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		st, h, err := c.DoJSON(req, &out)
		return st, h, err, out
	}
	if st, h, err, out := do("/run", ""); err != nil || st != 200 || out.ID != 42 || h.Get("ETag") != `"v1"` {
		t.Errorf("200: %d %v %v %+v", st, h, err, out)
	}
	if st, _, err, out := do("/run", `"v1"`); err != nil || st != 304 || out.ID != 0 {
		t.Errorf("304 is not an error: %d %v %+v", st, err, out)
	}
	if st, _, err, _ := do("/none", ""); err != nil || st != 204 {
		t.Errorf("204: %d %v", st, err)
	}
	var pe *Error
	if _, _, err, _ := do("/garbage", ""); !errors.As(err, &pe) || pe.Class != ClassTransient || pe.Definite {
		t.Errorf("garbage body: %v", err)
	}
}

func TestHTTP_ErrorClassification(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		code := http.StatusOK
		switch r.URL.Path {
		case "/429":
			h.Set("Retry-After", "7")
			code = 429
		case "/429-date":
			h.Set("Retry-After", now.Add(40*time.Second).Format(http.TimeFormat))
			code = 429
		case "/429-bare":
			code = 429
		case "/403-primary":
			h.Set("X-RateLimit-Remaining", "0")
			h.Set("X-RateLimit-Reset", strconv.FormatInt(now.Add(90*time.Second).Unix(), 10))
			code = 403
		case "/403-secondary":
			h.Set("Retry-After", "30")
			code = 403
		case "/403":
			h.Set("X-RateLimit-Remaining", "4999")
			code = 403
		case "/401":
			code = 401
		case "/404":
			code = 404
		case "/422":
			code = 422
		case "/500":
			code = 500
		case "/503":
			code = 503
		case "/reset":
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		case "/slow":
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		w.WriteHeader(code)
		io.WriteString(w, `{"message":"nope"}`)
	}))
	defer srv.Close()
	defer close(release)

	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	refusedAddr := closed.Addr().String()
	closed.Close()

	for _, tc := range []struct {
		name, base, path string
		class            ErrClass
		definite         bool
		retry            time.Duration
		status           int
	}{
		{"429 Retry-After seconds", srv.URL, "/429", ClassRateLimit, true, 7 * time.Second, 429},
		{"429 Retry-After date", srv.URL, "/429-date", ClassRateLimit, true, 40 * time.Second, 429},
		{"429 no hint", srv.URL, "/429-bare", ClassRateLimit, true, 0, 429},
		{"403 exhausted, reset header", srv.URL, "/403-primary", ClassRateLimit, true, 90 * time.Second, 403},
		{"403 secondary limit, Retry-After", srv.URL, "/403-secondary", ClassRateLimit, true, 30 * time.Second, 403},
		{"403 with quota left", srv.URL, "/403", ClassAuth, true, 0, 403},
		{"401", srv.URL, "/401", ClassAuth, true, 0, 401},
		{"404", srv.URL, "/404", ClassInvalid, true, 0, 404},
		{"422", srv.URL, "/422", ClassInvalid, true, 0, 422},
		{"500", srv.URL, "/500", ClassTransient, false, 0, 500},
		{"503", srv.URL, "/503", ClassTransient, false, 0, 503},
		{"connection reset", srv.URL, "/reset", ClassTransient, false, 0, 0},
		{"timeout", srv.URL, "/slow", ClassTransient, false, 0, 0},
		{"connection refused", "http://" + refusedAddr, "/x", ClassTransient, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient(t, tc.base)
			c.Now = func() time.Time { return now }
			c.Timeout = 150 * time.Millisecond
			resp, err := get(t, c, tc.path)
			if err == nil {
				resp.Body.Close()
				t.Fatal("no error")
			}
			var pe *Error
			if !errors.As(err, &pe) {
				t.Fatalf("err %T %v is not a *provider.Error", err, err)
			}
			if pe.Class != tc.class || pe.Definite != tc.definite || pe.RetryAfter != tc.retry {
				t.Errorf("class %s definite %v retry %v; want %s %v %v (%v)", pe.Class, pe.Definite, pe.RetryAfter, tc.class, tc.definite, tc.retry, err)
			}
			var se *StatusError
			if got := errors.As(err, &se); got != (tc.status != 0) || (got && se.Status != tc.status) {
				t.Errorf("StatusError = %+v, want status %d", se, tc.status)
			}
		})
	}
}

// A signed URL's host is not the provider: its 401/403 says nothing about our credential.
func TestHTTP_OffOriginForbiddenIsNotAuth(t *testing.T) {
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer blob.Close()
	c := newClient(t, "https://api.example.com")
	_, err := c.Download(context.Background(), blob.URL+"/expired")
	var pe *Error
	if !errors.As(err, &pe) || pe.Class != ClassInvalid || !pe.Definite {
		t.Errorf("err = %v", err)
	}
}

func TestHTTP_ErrorTextNeverHoldsTheTokenOrASignedURL(t *testing.T) {
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	refused := "http://" + closed.Addr().String()
	closed.Close()

	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "failed %s?sig=%s", r.URL.Path, testSig)
	}))
	defer blob.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo-token": // a vendor error that repeats the credential
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, "bad request: Authorization: Bearer %s (x-auth-token %s) at %s", testToken, testToken, r.URL.RequestURI())
		case "/to-blob":
			http.Redirect(w, r, blob.URL+"/secret/path?sig="+testSig, http.StatusFound)
		}
	}))
	defer api.Close()

	c := newClient(t, api.URL)
	refusedClient := newClient(t, refused)
	var errs []error
	for _, do := range []func() (*http.Response, error){
		func() (*http.Response, error) { return get(t, c, "/echo-token?sig="+testSig) },
		func() (*http.Response, error) { return get(t, c, "/to-blob") }, // 500 on the second origin
		func() (*http.Response, error) {
			return c.Download(context.Background(), blob.URL+"/secret/path?sig="+testSig)
		},
		func() (*http.Response, error) {
			return c.Download(context.Background(), refused+"/secret/path?sig="+testSig)
		},
		func() (*http.Response, error) { return get(t, refusedClient, "/x?sig="+testSig) },
	} {
		resp, err := do()
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected an error")
		}
		errs = append(errs, err)
	}
	for i, err := range errs {
		for _, secret := range []string{testToken, testSig, "sig=", "/secret"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %d contains %q: %s", i, secret, err)
			}
		}
		var pe *Error
		if !errors.As(err, &pe) {
			t.Errorf("error %d is %T", i, err)
		}
	}
	if !strings.Contains(errs[0].Error(), redactedValue) || !strings.Contains(errs[0].Error(), "400") {
		t.Errorf("the vendor's message should survive with the token masked: %s", errs[0])
	}
}
