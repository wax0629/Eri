// Package builtin embeds official built-in assets (such as default Pack skills)
// into the single eri binary via io/fs.FS.
//
// Dependency boundary: leaf static asset package; MUST NOT import any repository package.
package builtin

import (
	"embed"
	"io/fs"
)

//go:embed all:skills
var rawSkillsFS embed.FS

// SkillsFS returns the embedded filesystem rooted at internal/builtin/skills.
func SkillsFS() (fs.FS, error) {
	return fs.Sub(rawSkillsFS, "skills")
}
