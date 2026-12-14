package server

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// The console is not in the repository: `internal/server/ui` is where `npm run
// build` in web/ writes the bundle, and the only tracked file there is a
// placeholder, so a checkout that has never built the console still compiles
// this directive. A release binary is built after that step, so it carries the
// bundle; a binary built straight from a checkout carries the placeholder alone
// and answers with what to run.
//
//go:embed all:ui
var uiFS embed.FS

// consoleNotBuilt is what a binary without a bundle answers at /.
const consoleNotBuilt = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>dmsx</title></head>
<body><h1>dmsx is running without a console</h1>
<p>This binary was built from a checkout where the console had not been built.</p>
<pre>cd web
npm ci
npm run build
cd ..
go build ./cmd/dmsx</pre>
<p>The HTTP API under <code>/api/</code> works either way.</p></body></html>
`

func registerAssets(r *gin.Engine) {
	root, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	assets, err := fs.Sub(root, "assets")
	if err != nil {
		panic(err)
	}
	r.GET("/assets/*filepath", gin.WrapH(http.StripPrefix("/assets/", http.FileServer(http.FS(assets)))))
	r.GET("/favicon.svg", func(c *gin.Context) {
		data, err := fs.ReadFile(root, "favicon.svg")
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		c.Data(http.StatusOK, "image/svg+xml", data)
	})
	r.NoRoute(func(c *gin.Context) {
		if c.Request.Method != http.MethodGet {
			c.Status(http.StatusNotFound)
			return
		}
		path := c.Request.URL.Path
		if strings.HasPrefix(path, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
			return
		}
		data, err := fs.ReadFile(root, "index.html")
		if err != nil {
			// No bundle in this binary. Saying so is more useful than an empty
			// 404, and 503 keeps a probe from reading it as a served console.
			c.Header("Cache-Control", "no-cache")
			c.Data(http.StatusServiceUnavailable, "text/html; charset=utf-8", []byte(consoleNotBuilt))
			return
		}
		c.Header("Cache-Control", "no-cache")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	})
}
