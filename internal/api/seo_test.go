package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yldm-tech/ci-status/internal/api"
)

const canonicalIndex = `<!doctype html><html><head><title>ci-status</title><link rel="canonical" href="https://ci.example.com/"></head><body></body></html>`

func TestRobotsPointsCrawlersAwayFromTheAPIAndAtTheSitemap(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", canonicalIndex)
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	resp, body := doGet(t, server.URL+"/robots.txt", nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("GET /robots.txt = %d %q, want 200 text/plain", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	for _, line := range []string{"User-agent: *", "Disallow: /api/", "Sitemap: https://ci.example.com/sitemap.xml"} {
		if !strings.Contains(body, line+"\n") {
			t.Errorf("robots.txt lacks %q:\n%s", line, body)
		}
	}
}

func TestSitemapListsTheCanonicalPage(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", canonicalIndex)
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	resp, body := doGet(t, server.URL+"/sitemap.xml", nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/xml") {
		t.Fatalf("GET /sitemap.xml = %d %q, want 200 application/xml", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(body, "<loc>https://ci.example.com/</loc>") || !strings.Contains(body, `xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"`) {
		t.Errorf("sitemap does not list the canonical page:\n%s", body)
	}
}

func TestWithoutACanonicalURLThereIsNoSitemap(t *testing.T) {
	for name, index := range map[string]string{
		"missing":  "<html>status</html>",
		"relative": `<html><link rel="canonical" href="/"></html>`,
		"scheme":   `<html><link rel="canonical" href="javascript:alert(1)"></html>`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeWebFile(t, dir, "index.html", index)
			server := newServer(&fakeStore{}, dir)
			defer server.Close()

			resp, body := doGet(t, server.URL+"/robots.txt", nil)
			if resp.StatusCode != http.StatusOK || strings.Contains(body, "Sitemap:") || !strings.Contains(body, "Disallow: /api/\n") {
				t.Errorf("GET /robots.txt = %d:\n%s\nwant 200 without a Sitemap line", resp.StatusCode, body)
			}
			if resp, _ := doGet(t, server.URL+"/sitemap.xml", nil); resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET /sitemap.xml = %d, want 404", resp.StatusCode)
			}
		})
	}
}

func TestSitemapEscapesTheCanonicalURL(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", `<html><link rel="canonical" href="https://ci.example.com/?a=1&amp;b=2"></html>`)
	server := newServer(&fakeStore{}, dir)
	defer server.Close()

	_, body := doGet(t, server.URL+"/sitemap.xml", nil)
	if !strings.Contains(body, "<loc>https://ci.example.com/?a=1&amp;b=2</loc>") {
		t.Errorf("sitemap loc not XML-escaped:\n%s", body)
	}
}

func TestPrivateInstanceIsNeitherIndexedNorCached(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", canonicalIndex)
	server := httptest.NewServer(api.New(&fakeStore{}, dir).WithPrivate(true).Handler())
	defer server.Close()

	resp, body := doGet(t, server.URL+"/robots.txt", nil)
	if resp.StatusCode != http.StatusOK || body != "User-agent: *\nDisallow: /\n" {
		t.Errorf("GET /robots.txt = %d:\n%s\nwant every path disallowed and no Sitemap line", resp.StatusCode, body)
	}
	if resp, _ := doGet(t, server.URL+"/sitemap.xml", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /sitemap.xml = %d, want 404", resp.StatusCode)
	}
	for _, path := range []string{"/", "/robots.txt", "/api/healthz", "/api/projects"} {
		resp, _ := doGet(t, server.URL+path, nil)
		if got := resp.Header.Get("X-Robots-Tag"); got != "noindex, nofollow" {
			t.Errorf("GET %s X-Robots-Tag = %q, want noindex, nofollow", path, got)
		}
		wantCache := ""
		if strings.HasPrefix(path, "/api/") {
			wantCache = "private, no-store"
		}
		if got := resp.Header.Get("Cache-Control"); wantCache != "" && got != wantCache {
			t.Errorf("GET %s Cache-Control = %q, want %q", path, got, wantCache)
		}
	}
}

func TestPublicInstanceSendsNoNoindex(t *testing.T) {
	dir := t.TempDir()
	writeWebFile(t, dir, "index.html", canonicalIndex)
	server := newServer(&fakeStore{}, dir)
	defer server.Close()
	for _, path := range []string{"/", "/api/healthz"} {
		if resp, _ := doGet(t, server.URL+path, nil); resp.Header.Get("X-Robots-Tag") != "" {
			t.Errorf("GET %s X-Robots-Tag = %q, want none on a public instance", path, resp.Header.Get("X-Robots-Tag"))
		}
	}
}
