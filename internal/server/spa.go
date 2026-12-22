package server

import (
	"crypto/sha256"
	"encoding/base64"
	"io/fs"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/c4lyp5o/ezllm/web"
)

// webFS is the dist/ tree compiled into this binary: the dashboard is always
// the one built with it (EZLLM_WEB_DIR was removed in 2.0.0).
func webFS() fs.FS {
	// //go:embed dist keeps the directory in the path (dist/index.html), so root
	// the FS at dist/ — otherwise every lookup misses and the dashboard 404s.
	if sub, err := fs.Sub(web.Dist, "dist"); err == nil {
		return sub
	}
	return web.Dist
}

// spa serves the dashboard on the catch-all "GET /" pattern.
//
// The mux gives every registered API route (/v1/*, /admin/*, /healthz) priority
// over this handler, so the API and the SPA share one origin — which is exactly
// what the unlock gate's copy promises ("The Go binary serves this SPA and the
// /admin API on one origin").
//
// Rules:
//   - existing file            → served, with immutable caching for hashed assets
//   - extensionless unknown    → index.html, so client-side routes
//     (/providers, /combos…) survive a hard refresh
//   - unknown WITH an extension → 404. A missing asset must never be masked by
//     index.html, or a broken deploy would render a blank page instead of failing.
//   - API-shaped paths         → JSON 404 as defence in depth, so a route that is
//     ever removed can never start answering HTML.
func (s *Server) spa(w http.ResponseWriter, r *http.Request) {
	p := path.Clean(strings.TrimPrefix(r.URL.Path, "/"))
	if p == "" || p == "." {
		p = "index.html"
	}
	if isAPIPath(p) {
		noSuchEndpoint(w, r)
		return
	}

	if _, err := fs.Stat(s.web, p); err != nil {
		// index.html missing is a BUILD problem, not a missing asset — say so,
		// otherwise a fresh clone looks like a routing bug.
		if p == "index.html" {
			writeErr(w, http.StatusNotFound, "not_found",
				"dashboard not built: run `npm run build` in web/")
			return
		}
		if path.Ext(p) != "" {
			writeErr(w, http.StatusNotFound, "not_found", "asset not found")
			return
		}
		p = "index.html"
		if _, err := fs.Stat(s.web, p); err != nil {
			writeErr(w, http.StatusNotFound, "not_found",
				"dashboard not built: run `npm run build` in web/")
			return
		}
	}

	switch {
	case strings.HasPrefix(p, "assets/"):
		// vite fingerprints these (index-CctAsTtl.css) → safe to cache forever
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	case p == "index.html":
		// must revalidate or a rebuilt dashboard never reaches the browser
		w.Header().Set("Cache-Control", "no-cache")
		// The admin shell: never framed (clickjacking), and scripts only from
		// this origin plus the hashed inline theme bootstrap.
		w.Header().Set("Content-Security-Policy", s.dashboardCSP())
		w.Header().Set("X-Frame-Options", "DENY")
	}

	r2 := r.Clone(r.Context())
	// FileServer 301s any path ending in /index.html ("./"), which would loop
	// the browser: / → /index.html → /. Hand it "/" for the shell — it serves
	// index.html itself — and the real path for assets.
	if p == "index.html" {
		r2.URL.Path = "/"
	} else {
		r2.URL.Path = "/" + p
	}
	http.FileServer(http.FS(s.web)).ServeHTTP(w, r2)
}

// apiPrefixes are the paths that belong to an API, never to the dashboard.
var apiPrefixes = []string{"v1/", "v1beta/", "api/", "admin/"}

func isAPIPath(p string) bool {
	if p == "healthz" || p == "metrics" {
		return true
	}
	for _, prefix := range apiPrefixes {
		if strings.HasPrefix(p+"/", prefix) {
			return true
		}
	}
	return false
}

// noSuchEndpoint answers an API path ezllm does not serve. logRequestPath
// masks the key a VS Code alias path carries.
func noSuchEndpoint(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusNotFound, "not_found", "no such endpoint: "+r.Method+" "+logRequestPath(r))
}

// inlineScriptRe matches inline <script> blocks (no src): index.html carries
// one, the theme bootstrap that must run before first paint.
var inlineScriptRe = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

// dashboardCSP is the shell's Content-Security-Policy. Inline scripts are
// allowed by hash, computed from the index.html actually being served, so a
// rebuilt dashboard can never ship a bootstrap the policy blocks — and no
// 'unsafe-inline' is needed for scripts. Styles keep 'unsafe-inline' (React
// and the chart library set style attributes). Computed once per process.
func (s *Server) dashboardCSP() string {
	s.cspOnce.Do(func() {
		var hashes []string
		if b, err := fs.ReadFile(s.web, "index.html"); err == nil {
			for _, m := range inlineScriptRe.FindAllSubmatch(b, -1) {
				sum := sha256.Sum256(m[1])
				hashes = append(hashes, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
			}
		}
		script := "'self'"
		if len(hashes) > 0 {
			script += " " + strings.Join(hashes, " ")
		}
		s.csp = strings.Join([]string{
			"default-src 'self'",
			"script-src " + script,
			"style-src 'self' 'unsafe-inline'",
			// Generated media previews (Services panel): data: URIs, blob:
			// object URLs for raw-bytes responses, and the provider's own
			// https URLs. Media never executes; scripts stay self + hash.
			"img-src 'self' data: blob: https:",
			"media-src 'self' data: blob: https:",
			"font-src 'self' data:",
			"connect-src 'self'",
			"object-src 'none'",
			"base-uri 'self'",
			"form-action 'self'",
			"frame-ancestors 'none'",
		}, "; ")
	})
	return s.csp
}
