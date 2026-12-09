// Package web embeds the built single-page web UI (web/dist).
//
// `npm run build` in this directory writes dist/. Only dist/README.md is
// tracked, so the binary still builds before the UI has been built; the
// server then shows a "web UI not built" page instead of the app.
package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var dist embed.FS

// Dist returns the built UI rooted at dist/.
func Dist() fs.FS {
	sub, err := fs.Sub(dist, "dist")
	if err != nil {
		panic(err) // unreachable: "dist" is a valid, embedded path
	}
	return sub
}
