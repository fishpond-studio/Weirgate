// Package webdist embeds the built Vue frontend.
//
// The build copies web/dist into assets/. The placeholder index.html keeps the
// package compilable before the frontend exists.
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
