package api

import (
	"encoding/xml"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// canonicalLink finds the page URL nsgo build writes into index.html from nsgo.yaml's web.url.
var canonicalLink = regexp.MustCompile(`<link rel="canonical" href="([^"]*)">`)

// canonicalURL is the absolute http(s) URL index.html names as canonical, or nil when it names none, so robots.txt and the sitemap follow nsgo.yaml's web.url without a setting of their own.
// The server answers for these two files because nsgo build cannot place a fixed-path file in the web output (https://github.com/nsgo-dev/nsgo/issues/3709).
func (s *Server) canonicalURL() *url.URL {
	if s.webDir == "" {
		return nil
	}
	page, err := os.ReadFile(filepath.Join(s.webDir, "index.html"))
	if err != nil {
		return nil
	}
	match := canonicalLink.FindSubmatch(page)
	if match == nil {
		return nil
	}
	u, err := url.Parse(html.UnescapeString(string(match[1])))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil
	}
	return u
}

func (s *Server) handleRobots(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	if s.private {
		b.WriteString("User-agent: *\nDisallow: /\n")
	} else {
		b.WriteString("User-agent: *\nAllow: /\nDisallow: /api/\n")
	}
	if page := s.canonicalURL(); page != nil && !s.private {
		b.WriteString("\nSitemap: " + page.ResolveReference(&url.URL{Path: "sitemap.xml"}).String() + "\n")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(b.String()))
}

// sitemap is the sitemap protocol's urlset: the app is one page, so it lists that page alone.
type sitemap struct {
	XMLName xml.Name     `xml:"urlset"`
	Xmlns   string       `xml:"xmlns,attr"`
	URLs    []sitemapURL `xml:"url"`
}

type sitemapURL struct {
	Loc        string `xml:"loc"`
	ChangeFreq string `xml:"changefreq"`
}

func (s *Server) handleSitemap(w http.ResponseWriter, r *http.Request) {
	page := s.canonicalURL()
	if page == nil || s.private {
		http.NotFound(w, r)
		return
	}
	body, err := xml.MarshalIndent(sitemap{
		Xmlns: "http://www.sitemaps.org/schemas/sitemap/0.9",
		URLs:  []sitemapURL{{Loc: page.String(), ChangeFreq: "always"}},
	}, "", "  ")
	if err != nil {
		http.Error(w, "sitemap", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(append([]byte(xml.Header), append(body, '\n')...))
}
