// Package webdist embeds the built React frontend.
//
// make web copies web/dist into assets/. The committed .gitkeep keeps the
// package compilable before the frontend is built.
package webdist

import (
	"embed"
	"io/fs"
)

//go:embed all:assets
var files embed.FS

// FS returns the embedded frontend files rooted at the build output.
func FS() fs.FS {
	sub, err := fs.Sub(files, "assets")
	if err != nil {
		return files
	}
	return sub
}
