package webui

import (
	"embed"
)

//go:embed index.html
var staticFiles embed.FS

// ReadIndex 返回嵌入的 index.html 内容
func ReadIndex() ([]byte, error) {
	return staticFiles.ReadFile("index.html")
}
