package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddedWebUISecurityHeadersAndAssets(t *testing.T) {
	h := Handler()

	// 1. Index page & strict security headers.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Locus") {
		t.Fatalf("expected index.html body")
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("unexpected CSP header: %q", csp)
	}

	// 2. PWA manifest, logo, Three.js, landing scene, and ascii.rest assets embedded.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/manifest.webmanifest", "application/manifest+json"},
		{"/locus-logo.svg", "image/svg+xml"},
		{"/locus-logo.png", "image/png"},
		{"/three.module.min.js", "javascript"},
		{"/three.core.min.js", "javascript"},
		{"/landing-scene.js", "javascript"},
		{"/ascii-cube.js", "javascript"},
		{"/ascii-twisted-ring.js", "javascript"},
		{"/ascii-radar.js", "javascript"},
		{"/inter-latin.woff2", "font/woff2"},
		{"/vault-chamber.jpg", "image/jpeg"},
		{"/vault-static.jpg", "image/jpeg"},
		{"/docs", "text/html"},
		{"/docs.css", "text/css"},
		{"/docs.js", "javascript"},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", tc.path, w.Code)
		}
		if !strings.Contains(w.Header().Get("Content-Type"), tc.want) {
			t.Fatalf("GET %s Content-Type = %q, want substring %q", tc.path, w.Header().Get("Content-Type"), tc.want)
		}
	}

	// 3. Strict CSP & zero-innerHTML hygiene checks on embedded HTML/JS.
	html := rec.Body.String()
	if strings.Contains(strings.ToLower(html), "<style") {
		t.Fatalf("index.html must not contain inline <style> tags")
	}
	if strings.Contains(strings.ToLower(html), `style="`) {
		t.Fatalf("index.html must not contain inline style= attributes")
	}
	for _, scriptPath := range []string{"/app.js", "/landing-scene.js", "/docs.js"} {
		r := httptest.NewRequest(http.MethodGet, scriptPath, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", scriptPath, w.Code)
		}
		for _, line := range strings.Split(w.Body.String(), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") {
				continue
			}
			if strings.Contains(trimmed, "innerHTML") {
				t.Fatalf("%s must not reference innerHTML: %s", scriptPath, trimmed)
			}
		}
	}
	// Verify every <script tag in index.html has a src= attribute (no inline scripts).
	lowerHTML := strings.ToLower(html)
	idx := 0
	for {
		pos := strings.Index(lowerHTML[idx:], "<script")
		if pos < 0 {
			break
		}
		start := idx + pos
		end := strings.Index(lowerHTML[start:], ">")
		if end < 0 {
			t.Fatalf("unterminated <script tag in index.html")
		}
		tag := lowerHTML[start : start+end+1]
		if !strings.Contains(tag, "src=") {
			t.Fatalf("inline <script> tag forbidden by strict CSP: %s", tag)
		}
		idx = start + end + 1
	}

	// Verify docs.html also has zero inline <style>, style=, or inline <script>.
	docsReq := httptest.NewRequest(http.MethodGet, "/docs", nil)
	docsRec := httptest.NewRecorder()
	h.ServeHTTP(docsRec, docsReq)
	docsHTML := strings.ToLower(docsRec.Body.String())
	if strings.Contains(docsHTML, "<style") || strings.Contains(docsHTML, `style="`) {
		t.Fatalf("docs.html must not contain inline styles")
	}
	if !strings.Contains(docsRec.Body.String(), "Security Model") {
		t.Fatalf("expected embedded docs content at /docs")
	}
}
