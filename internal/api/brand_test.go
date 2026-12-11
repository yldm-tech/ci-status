package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yldm-tech/ci-status/internal/api"
)

// brandedSite writes the head of a page and a manifest as nsgo build emits them, plus a precompressed page that still names the bundled icons.
func brandedSite(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"index.html": `<link rel="icon" href="icon.b74ce6c3d1.png"><link rel="apple-touch-icon" href="apple-touch-icon.e4f9588077.png">` +
			`<div class="nsgo-launch"><img class="nsgo-launch-icon" src="icon.b74ce6c3d1.png" alt=""></div><script src="nsgo.2fc7bce8c7.js"></script>`,
		"index.html.br":           "compressed page naming icon.b74ce6c3d1.png",
		"manifest.webmanifest":    `{"icons":[{"src":"icon-192.3cf897dc3c.png","sizes":"192x192"},{"src":"icon-512.a43ff3fb2f.png","sizes":"512x512"}]}`,
		"icon.b74ce6c3d1.png":     "png",
		"icon-192.3cf897dc3c.png": "png",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func get(t *testing.T, client *http.Client, url string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func TestOrgInstanceNamesItsAvatarAsIcon(t *testing.T) {
	server := httptest.NewServer(api.New(&fakeStore{}, brandedSite(t)).WithOrg("everyapi-ai").Handler())
	defer server.Close()

	for _, path := range []string{"/", "/index.html"} {
		// Accept-Encoding asks for the precompressed page, which still holds the bundled names; the rewritten page must win.
		resp, body := get(t, noRedirect, server.URL+path, "Accept-Encoding", "br")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "" {
			t.Fatalf("GET %s = %d, encoding %q", path, resp.StatusCode, resp.Header.Get("Content-Encoding"))
		}
		if strings.Contains(body, "icon.b74ce6c3d1.png") || strings.Contains(body, "apple-touch-icon.e4f9588077.png") {
			t.Errorf("GET %s still names a bundled icon: %s", path, body)
		}
		if strings.Count(body, `"org-icon.png"`) != 3 || !strings.Contains(body, "nsgo.2fc7bce8c7.js") {
			t.Errorf("GET %s = %s; want the favicon, touch icon and launch icon on org-icon.png and the rest untouched", path, body)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", path, got)
		}
	}

	resp, body := get(t, noRedirect, server.URL+"/manifest.webmanifest")
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "icon-192.") || strings.Count(body, `"org-icon.png"`) != 2 {
		t.Errorf("manifest = %d %s; want both icons on org-icon.png", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/manifest+json" {
		t.Errorf("manifest Content-Type = %q", got)
	}

	resp, _ = get(t, noRedirect, server.URL+"/org-icon.png")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://github.com/everyapi-ai.png?size=512" {
		t.Errorf("org-icon.png = %d to %q; want a redirect to the org's avatar", resp.StatusCode, resp.Header.Get("Location"))
	}

	// The bundled files themselves stay as built, for a cached page that still names them.
	if resp, body := get(t, noRedirect, server.URL+"/icon.b74ce6c3d1.png"); resp.StatusCode != http.StatusOK || body != "png" {
		t.Errorf("bundled icon = %d %q", resp.StatusCode, body)
	}
}

func TestNSGoAndUnsetOrgKeepTheBundledIcon(t *testing.T) {
	for _, org := range []string{"nsgo-dev", "NSGO-Dev", "", "../evil", "-bad"} {
		s := api.New(&fakeStore{}, brandedSite(t))
		if org != "" {
			s = s.WithOrg(org)
		}
		server := httptest.NewServer(s.Handler())
		_, body := get(t, noRedirect, server.URL+"/")
		if !strings.Contains(body, "icon.b74ce6c3d1.png") || strings.Contains(body, "org-icon.png") {
			t.Errorf("org %q page = %s; want the bundled icons", org, body)
		}
		if resp, _ := get(t, noRedirect, server.URL+"/org-icon.png"); resp.StatusCode != http.StatusNotFound {
			t.Errorf("org %q org-icon.png = %d, want 404", org, resp.StatusCode)
		}
		server.Close()
	}
}
