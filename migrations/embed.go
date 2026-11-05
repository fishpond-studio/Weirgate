// Package migrations embeds the SQL migration files so the binary can apply
// them without shipping a separate directory.
package migrations

import (
	"embed"
	"io/fs"
)

//go:embed *.sql
var files embed.FS

// FS returns the embedded migration files.
func FS() fs.FS { return files }
