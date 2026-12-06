// Package prompts contains the authoring guide shared by desktop and repair sessions.
package prompts

import _ "embed"

//go:embed create-flow.md
var Authoring string
