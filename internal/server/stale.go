package server

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"dmsx/internal/app"
)

// registerBackupStale exposes the plans whose last successful backup is older
// than the stale threshold, so the console can point them out.
func registerBackupStale(r gin.IRoutes, application *app.App) {
	r.GET("/api/backups/stale", func(c *gin.Context) {
		rows, err := application.ListStalePlans(c.Request.Context(), time.Now().UTC())
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, rows)
	})
}
