//go:build !embedweb

// Package webui exposes the built frontend static bundle when compiled with -tags embedweb.
//
// Dependency boundary: leaf static asset package; MUST NOT import any repository package.
package webui

import "io/fs"

// DistFS returns nil, false in default (Go-only) builds where web assets are not embedded.
func DistFS() (fs.FS, bool) {
	return nil, false
}
