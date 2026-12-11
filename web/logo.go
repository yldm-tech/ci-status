package main

import (
	_ "embed"

	"github.com/nsgo-dev/nsgo/core"
)

// logoSVG is the NSGo app icon: the logo from nsgo-dev/nsgo website/src/assets/logo.svg on the rounded blue tile of website/public/icon.png, redrawn as a vector. assets/Icon.png is the same drawing at 1024 pixels, which nsgo build turns into the favicon and the web app icons.
//
//go:embed assets/logo.svg
var logoSVG []byte

// nsgoLogo draws the NSGo logo tile size points wide.
func nsgoLogo(size core.Points) core.Node {
	return core.Image{Source: core.ImageSource{Data: logoSVG, Size: core.Size{Width: size, Height: size}}, Label: "NSGo",
		Style: core.Style{Width: core.Pt(size), Height: core.Pt(size), FlexShrink: core.Shrink(0)}}
}

// orgAvatarURL is the address of an org's GitHub avatar at twice the 58-point tile, or "" for a login GitHub would not accept, which keeps an arbitrary string out of the URL. Logins are letters, digits and hyphens, at most 39 characters, neither starting nor ending with a hyphen.
func orgAvatarURL(org string) string {
	if org == "" || len(org) > 39 || org[0] == '-' || org[len(org)-1] == '-' {
		return ""
	}
	for _, r := range org {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return ""
		}
	}
	return "https://github.com/" + org + ".png?size=116"
}
