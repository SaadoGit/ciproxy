// Package webui serves the public assets of the hub's management dashboard.
package webui

import (
	"embed"
	"net/http"
	"strings"
)

//go:embed assets/*
var assets embed.FS

// ServeHTTP serves only dashboard assets. All API requests go through the
// hub's existing client authentication.
func ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if r.URL.Path == "/ui" {
		http.Redirect(w, r, "/ui/", http.StatusPermanentRedirect)
		return
	}

	name := strings.TrimPrefix(r.URL.Path, "/ui/")
	var contentType string
	switch name {
	case "":
		name = "index.html"
		contentType = "text/html"
	case "style.css":
		contentType = "text/css"
	case "app.js", "api.js", "views.js", "output.js":
		contentType = "text/javascript"
	default:
		http.NotFound(w, r)
		return
	}
	body, err := assets.ReadFile("assets/" + name)
	if err != nil {
		http.Error(w, "dashboard asset missing", http.StatusInternalServerError)
		return
	}
	h.Set("Content-Type", contentType+"; charset=utf-8")
	_, _ = w.Write(body)
}
