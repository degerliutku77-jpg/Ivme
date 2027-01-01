// Package web contains the user interface. It is plain HTML, CSS and
// JavaScript with no build step, embedded into the binary.
package web

import (
	"embed"
	"io/fs"
)

//go:embed index.html app.css app.js icon.svg lang logos pdf
var files embed.FS

// Files returns the UI file system.
func Files() fs.FS { return files }
