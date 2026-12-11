package api

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// orgIconFile is the name the page and the web manifest use for the icon of an instance that watches another org than nsgo-dev. The build bakes the NSGo icon into icon.<hash>.png and its siblings, and one image serves every instance, so the org's icon is chosen here at run time instead.
const orgIconFile = "org-icon.png"

// bundledIcon matches the icon files nsgo build writes and index.html and manifest.webmanifest name: the favicon, which the launch screen also shows, the Apple touch icon, and the manifest's 192 and 512 pixel icons. They are served as immutable for a year, so an instance does not redirect them; it names another file in the two documents, which are revalidated on every load.
var bundledIcon = regexp.MustCompile(`\b(?:apple-touch-icon|icon(?:-192|-512)?)\.[0-9a-f]{8,}\.png\b`)

// orgAvatarURL is the org's GitHub avatar at 512 pixels, or "" when the instance keeps the bundled icon: for nsgo-dev, whose avatar the bundled icon is, for no org, and for a string GitHub would not accept as a login, which keeps it out of the URL. Logins are letters, digits and hyphens, at most 39 characters, neither starting nor ending with a hyphen.
func orgAvatarURL(org string) string {
	if org == "" || strings.EqualFold(org, "nsgo-dev") || len(org) > 39 || org[0] == '-' || org[len(org)-1] == '-' {
		return ""
	}
	for _, r := range org {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return ""
		}
	}
	return "https://github.com/" + org + ".png?size=512"
}

// brandedDocument serves index.html or manifest.webmanifest with the bundled icon names replaced by orgIconFile, and reports false when the instance keeps the bundled icon or target is neither document, leaving it to serveStatic. The rewritten body is served uncompressed: the precompressed variants hold the bundled names.
func (s *Server) brandedDocument(w http.ResponseWriter, r *http.Request, target string) bool {
	if orgAvatarURL(s.org) == "" {
		return false
	}
	var contentType string
	switch filepath.Base(target) {
	case "index.html":
		contentType = "text/html; charset=utf-8"
	case "manifest.webmanifest":
		contentType = "application/manifest+json"
	default:
		return false
	}
	body, err := os.ReadFile(target)
	if err != nil {
		return false
	}
	body = bundledIcon.ReplaceAll(body, []byte(orgIconFile))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-cache")
	var modTime time.Time
	if info, err := os.Stat(target); err == nil {
		modTime = info.ModTime()
	}
	http.ServeContent(w, r, filepath.Base(target), modTime, bytes.NewReader(body))
	return true
}

// handleOrgIcon sends the org icon to the org's GitHub avatar. A day's cache keeps a changed avatar from staying for long, and an instance that keeps the bundled icon never names this file.
func (s *Server) handleOrgIcon(w http.ResponseWriter, r *http.Request) {
	avatar := orgAvatarURL(s.org)
	if avatar == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.Redirect(w, r, avatar, http.StatusFound)
}
