// Package web 内嵌前端静态资源，保证主控单文件部署。
package web

import "embed"

//go:embed favicon.svg index.html app.css app.js chart.js node.html node.js admin.html admin.css admin.js
var FS embed.FS
