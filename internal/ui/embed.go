package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedDist embed.FS

func defaultWebFS() (fs.FS, error) {
	return fs.Sub(embeddedDist, "dist")
}
