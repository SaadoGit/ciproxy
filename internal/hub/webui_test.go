package hub

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestWebUI(t *testing.T) {
	h := newHarness(t)
	h.start()

	client := *h.srv.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	for _, tc := range []struct {
		path, mediaType, content string
	}{
		{"/ui/", "text/html", `<script type="module" src="app.js"></script>`},
		{"/ui/style.css", "text/css", `:root[data-theme="dark"]`},
		{"/ui/app.js", "text/javascript", `from './api.js'`},
		{"/ui/api.js", "text/javascript", "Authorization"},
		{"/ui/views.js", "text/javascript", "runsTable"},
		{"/ui/output.js", "text/javascript", "X-Ciproxy-Next-Offset"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res, err := client.Get(h.srv.URL + tc.path)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != tc.mediaType+"; charset=utf-8" {
				t.Fatalf("GET %s: status %d, Content-Type %q", tc.path, res.StatusCode, res.Header.Get("Content-Type"))
			}
			if !strings.Contains(string(body), tc.content) || strings.Contains(string(body), testToken) {
				t.Fatal("dashboard asset is missing expected content or contains a client token")
			}
			checkWebUIHeaders(t, res.Header)
		})
	}

	res, err := client.Get(h.srv.URL + "/ui")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusPermanentRedirect || res.Header.Get("Location") != "/ui/" {
		t.Fatalf("GET /ui: status %d, Location %q", res.StatusCode, res.Header.Get("Location"))
	}
	checkWebUIHeaders(t, res.Header)

	res, err = client.Get(h.srv.URL + "/ui/missing.js")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown static asset: got %d, want 404", res.StatusCode)
	}
	checkWebUIHeaders(t, res.Header)

	for _, req := range []struct{ method, path string }{
		{"GET", "/v1/status"},
		{"GET", "/v1/runs/example"},
		{"GET", "/v1/runs/example/legs/fast/log"},
		{"GET", "/v1/runs/example/legs/fast/artifacts"},
		{"POST", "/v1/runs/example/cancel"},
		{"POST", "/v1/providers/mac-1/disabled"},
		{"POST", "/v1/providers/mac-1/probe"},
		{"POST", "/v1/providers/mac-1/power"},
	} {
		r, err := http.NewRequest(req.method, h.srv.URL+req.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s without bearer: got %d, want 401", req.method, req.path, res.StatusCode)
		}
	}
}

func checkWebUIHeaders(t *testing.T, h http.Header) {
	t.Helper()
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
	} {
		if got := h.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}
