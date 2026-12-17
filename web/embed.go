package web

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var embeddedDist embed.FS

// DistFS 返回内嵌的前端构建产物目录视图。
func DistFS() (fs.FS, error) {
	return fs.Sub(embeddedDist, "dist")
}
