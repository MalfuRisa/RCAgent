// Package assets provides the resources compiled into rcagent.
package assets

import "embed"

//go:embed concepts.json RCAgent.html skills
var FS embed.FS
