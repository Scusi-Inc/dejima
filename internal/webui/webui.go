// Package webui serves the embedded phone client.
//
// It is a separate package from api only so the embedded tree and its handler
// sit beside each other rather than inside the 4,000-line server.
package webui

import (
	"io/fs"
	"net/http"
	"path"
	"strings"

	dejima "github.com/aoos/dejima"
)

// Prefix is where the client is mounted. Not "/" — the daemon's root is an API
// surface, and taking "/" would make every future API path a collision.
const Prefix = "/app"

// contentTypes is spelled out rather than left to mime.TypeByExtension, whose
// answers come from the host's mime.types and therefore differ between
// machines. A daemon that serves app.js as text/plain on one host and
// text/javascript on another is a bug nobody can reproduce.
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".json": "application/json",
	".svg":  "image/svg+xml",
	".png":  "image/png",
	".webp": "image/webp",
	".ico":  "image/x-icon",
}

// Handler serves the embedded web/ tree under Prefix.
//
// It writes files itself instead of wrapping http.FileServer, which redirects
// any path ending in /index.html to "./" — so serving the app shell through it
// answers the client's own URL with a 301 loop.
//
// Unknown paths return index.html, because the client routes on the URL
// fragment and a reload of /app/anything must still boot the app. Paths that
// LOOK like assets 404 honestly: swallowing a missing .js into an HTML page
// gives a blank screen and a console syntax error, which is a long way from
// "that file is not there".
func Handler() http.Handler {
	sub, err := fs.Sub(dejima.MobileWebFS, "web")
	if err != nil {
		// Unreachable unless the embed directive and the tree disagree, which
		// TestMobileWebAssetsAreEmbedded catches at test time.
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "web client not embedded", http.StatusInternalServerError)
		})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, Prefix)
		p = path.Clean("/" + strings.TrimPrefix(p, "/"))[1:] // never escapes web/
		if p == "" || p == "." {
			p = "index.html"
		}

		body, readErr := fs.ReadFile(sub, p)
		if readErr != nil {
			if hasAssetExt(p) {
				http.NotFound(w, r)
				return
			}
			p = "index.html"
			if body, readErr = fs.ReadFile(sub, p); readErr != nil {
				http.Error(w, "web client not embedded", http.StatusInternalServerError)
				return
			}
		}

		if ct := contentTypes[strings.ToLower(path.Ext(p))]; ct != "" {
			w.Header().Set("Content-Type", ct)
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		// The client ships inside the daemon binary, so its version IS the
		// daemon's. no-cache keeps a stale app from outliving a daemon update;
		// the whole tree is a few KB.
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
	})
}

// hasAssetExt reports whether a path is asking for a file rather than a route.
func hasAssetExt(p string) bool {
	return strings.Contains(p[strings.LastIndex(p, "/")+1:], ".")
}
