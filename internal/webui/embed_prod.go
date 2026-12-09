//go:build embedweb

// Package webui exposes the built frontend static bundle when compiled with -tags embedweb.
//
// Dependency boundary: leaf static asset package; MUST NOT import any repository package.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var rawDistFS embed.FS

// DistFS returns the embedded web/dist filesystem.
func DistFS() (fs.FS, bool) {
	sub, err := fs.Sub(rawDistFS, "dist")
	if err != nil {
		return nil, false
	}
	return sub, true
}
