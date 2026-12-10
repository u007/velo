// Package skills embeds the Claude Code skill shipped with velo.
package skills

import _ "embed"

// Velo is the velo skill file (skills/velo/SKILL.md).
//
//go:embed velo/SKILL.md
var Velo []byte
