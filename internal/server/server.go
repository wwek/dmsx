package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"dmsx/internal/app"
	"dmsx/internal/healthcheck"
)

// New builds the Gin engine that serves the console and the JSON API.
// The shape follows Databasus (Apache-2.0): gin.New, recovery, route groups.
// The handlers and session rules are dmsx's own. The console is a Vite/React
// build embedded from ui/.
func New(application *app.App) http.Handler {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
	store := newSessions(application.PasswordChangedAt)
	r.Use(store.requireAuth())

	registerSession(r, application, store)
	registerAPI(r, application)
	registerAssets(r)
	return r
}

func registerAPI(r gin.IRoutes, application *app.App) {
	r.GET("/api/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	r.GET("/api/databases", func(c *gin.Context) {
		rows, err := application.ListDatabases(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/databases", func(c *gin.Context) {
		var in app.Database
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateDatabase(c.Request.Context(), in)
		respond(c, row, err)
	})
	r.PUT("/api/databases/:id", func(c *gin.Context) {
		var in app.Database
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.UpdateDatabase(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.DELETE("/api/databases/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteDatabase(c.Request.Context(), c.Param("id")))
	})
	r.POST("/api/databases/:id/test", func(c *gin.Context) {
		respondOK(c, application.TestDatabase(c.Request.Context(), c.Param("id")))
	})
	// discover lists the databases the stored login can reach. The install's
	// system databases come back on a separate list the console never offers
	// for selection.
	// physical-tools says whether the host of this connection can run the tool
	// a physical backup needs. The console asks before it offers that mode, so
	// a missing xtrabackup reads as "not available here", not as a failed run.
	r.GET("/api/databases/:id/physical-tools", func(c *gin.Context) {
		row, err := application.PhysicalTools(c.Request.Context(), c.Param("id"))
		respond(c, row, err)
	})
	r.POST("/api/databases/:id/discover", func(c *gin.Context) {
		found, err := application.DiscoverDatabases(c.Request.Context(), c.Param("id"))
		respond(c, found, err)
	})
	r.POST("/api/databases/:id/backup-user", func(c *gin.Context) {
		var in struct {
			Replication bool `json:"replication"`
		}
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateBackupUser(c.Request.Context(), c.Param("id"), in.Replication)
		respond(c, row, err)
	})
	r.PUT("/api/databases/:id/healthcheck", func(c *gin.Context) {
		var in healthcheck.Config
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.SetHealthCheck(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.GET("/api/healthchecks", func(c *gin.Context) {
		rows, err := application.ListHealth(c.Request.Context())
		respond(c, rows, err)
	})

	r.GET("/api/notifiers", func(c *gin.Context) {
		rows, err := application.ListNotifiers(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/notifiers/probe", func(c *gin.Context) {
		var in app.Notifier
		if !bindJSON(c, &in) {
			return
		}
		respondOK(c, application.ProbeNotifier(c.Request.Context(), in))
	})
	r.POST("/api/notifiers", func(c *gin.Context) {
		var in app.Notifier
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateNotifier(c.Request.Context(), in)
		respond(c, row, err)
	})
	r.PUT("/api/notifiers/:id", func(c *gin.Context) {
		var in app.Notifier
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.UpdateNotifier(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.DELETE("/api/notifiers/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteNotifier(c.Request.Context(), c.Param("id")))
	})
	r.POST("/api/notifiers/:id/test", func(c *gin.Context) {
		respondOK(c, application.TestNotifier(c.Request.Context(), c.Param("id")))
	})
	r.GET("/api/audit", func(c *gin.Context) {
		rows, err := application.ListAudit(c.Request.Context(), 500)
		respond(c, rows, err)
	})

	r.GET("/api/storages", func(c *gin.Context) {
		rows, err := application.ListStorages(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/storages/probe", func(c *gin.Context) {
		var in app.Storage
		if !bindJSON(c, &in) {
			return
		}
		respondOK(c, application.ProbeStorage(c.Request.Context(), in))
	})
	r.POST("/api/storages", func(c *gin.Context) {
		var in app.Storage
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateStorage(c.Request.Context(), in)
		respond(c, row, err)
	})
	r.PUT("/api/storages/:id", func(c *gin.Context) {
		var in app.Storage
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.UpdateStorage(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.DELETE("/api/storages/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteStorage(c.Request.Context(), c.Param("id")))
	})
	r.POST("/api/storages/:id/test", func(c *gin.Context) {
		respondOK(c, application.TestStorage(c.Request.Context(), c.Param("id")))
	})

	r.GET("/api/backups/configs", func(c *gin.Context) {
		rows, err := application.ListConfigs(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/backups/configs", func(c *gin.Context) {
		var in app.BackupConfig
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateConfig(c.Request.Context(), in)
		respond(c, row, err)
	})
	r.PUT("/api/backups/configs/:id", func(c *gin.Context) {
		var in app.BackupConfig
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.UpdateConfig(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.DELETE("/api/backups/configs/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteConfig(c.Request.Context(), c.Param("id")))
	})
	r.POST("/api/backups/configs/:id/run", func(c *gin.Context) {
		var in struct {
			ForceFull bool `json:"forceFull"`
		}
		_ = c.ShouldBindJSON(&in) // empty body means a normal run
		row, err := application.StartBackup(c.Request.Context(), c.Param("id"), in.ForceFull)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.GET("/api/backups/runs", func(c *gin.Context) {
		rows, err := application.ListRuns(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/runs/:id/cancel", func(c *gin.Context) {
		application.Cancel(c.Param("id"))
		application.Audit(c.Request.Context(), "job.cancel", c.Param("id"))
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	r.DELETE("/api/backups/runs/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteRun(c.Request.Context(), c.Param("id")))
	})
	r.GET("/api/backups/restores", func(c *gin.Context) {
		rows, err := application.ListRestores(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/backups/runs/:id/restore", func(c *gin.Context) {
		var in app.RestoreTarget
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.StartRestore(c.Request.Context(), c.Param("id"), in)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	// download reads one object of a run. A run with several databases needs
	// the database named in the query.
	r.GET("/api/backups/runs/:id/download", func(c *gin.Context) {
		body, name, err := application.OpenRunDatabase(c.Request.Context(), c.Param("id"), c.Query("database"))
		if err != nil {
			writeError(c, err)
			return
		}
		defer body.Close()
		c.Header("Content-Type", "application/octet-stream")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		_, _ = io.Copy(c.Writer, body)
	})
	// manifest is the list of objects of a run with several databases.
	r.GET("/api/backups/runs/:id/manifest", func(c *gin.Context) {
		body, name, err := application.OpenManifest(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		defer body.Close()
		c.Header("Content-Type", "application/json; charset=utf-8")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		_, _ = io.Copy(c.Writer, body)
	})
	r.GET("/api/wal/segments", func(c *gin.Context) {
		rows, err := application.ListWalSegments(c.Request.Context(), c.Query("databaseId"))
		respond(c, rows, err)
	})
	r.GET("/api/wal/pitr-guide", func(c *gin.Context) {
		text, err := application.PITRGuide(c.Request.Context(), c.Query("databaseId"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.String(http.StatusOK, text)
	})

	r.GET("/api/archive/plans", func(c *gin.Context) {
		rows, err := application.ListArchivePlans(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/archive/plans", func(c *gin.Context) {
		var in app.ArchivePlan
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateArchivePlan(c.Request.Context(), in)
		respond(c, row, err)
	})
	r.PUT("/api/archive/plans/:id", func(c *gin.Context) {
		var in app.ArchivePlan
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.UpdateArchivePlan(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.DELETE("/api/archive/plans/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteArchivePlan(c.Request.Context(), c.Param("id")))
	})
	r.POST("/api/archive/plans/:id/run", func(c *gin.Context) {
		row, err := application.RunArchivePlan(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.GET("/api/archive/jobs", func(c *gin.Context) {
		rows, err := application.ListArchives(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/archive/jobs", func(c *gin.Context) {
		var in app.ArchiveJob
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.StartArchive(c.Request.Context(), in)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.GET("/api/archive/jobs/:id", func(c *gin.Context) {
		row, err := application.GetArchive(c.Request.Context(), c.Param("id"))
		respond(c, row, err)
	})
	// batches is the delete list: one checkpoint per sealed batch.
	r.GET("/api/archive/jobs/:id/batches", func(c *gin.Context) {
		rows, err := application.ListArchiveBatches(c.Request.Context(), c.Param("id"))
		respond(c, rows, err)
	})
	// manifest is the sealed list of objects a purge is allowed to act on.
	r.GET("/api/archive/jobs/:id/manifest", func(c *gin.Context) {
		body, name, err := application.OpenArchiveManifest(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		defer body.Close()
		c.Header("Content-Type", "application/json; charset=utf-8")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
		_, _ = io.Copy(c.Writer, body)
	})
	// purge deletes the rows a staged run holds. It refuses a run that did not
	// finish staging or whose manifest is missing.
	r.POST("/api/archive/jobs/:id/purge", func(c *gin.Context) {
		row, err := application.StartPurge(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.POST("/api/archive/jobs/:id/resume", func(c *gin.Context) {
		row, err := application.ResumeArchive(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	// stop asks a staging pass to stop between batches and keeps its batches.
	r.POST("/api/archive/jobs/:id/stop", func(c *gin.Context) {
		row, err := application.StopArchive(c.Request.Context(), c.Param("id"))
		respond(c, row, err)
	})
	r.POST("/api/archive/jobs/:id/restore", func(c *gin.Context) {
		var in app.ArchiveRestoreRequest
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.StartArchiveRestore(c.Request.Context(), c.Param("id"), in)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.GET("/api/archive/restores", func(c *gin.Context) {
		rows, err := application.ListArchiveRestores(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/cold-query", func(c *gin.Context) {
		var in app.ColdRequest
		if !bindJSON(c, &in) {
			return
		}
		rows, err := application.ColdQuery(c.Request.Context(), in)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"rows": rows})
	})

	// File backups: restic snapshots of directories on this machine.
	// The answer is a state, not an error: a machine without restic still
	// reads why file snapshots are unavailable here.
	r.GET("/api/files/tool", func(c *gin.Context) {
		c.JSON(http.StatusOK, application.FileTool(c.Request.Context()))
	})
	r.GET("/api/files/plans", func(c *gin.Context) {
		rows, err := application.ListFilePlans(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/files/plans", func(c *gin.Context) {
		var in app.FilePlan
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.CreateFilePlan(c.Request.Context(), in)
		respond(c, row, err)
	})
	r.PUT("/api/files/plans/:id", func(c *gin.Context) {
		var in app.FilePlan
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.UpdateFilePlan(c.Request.Context(), c.Param("id"), in)
		respond(c, row, err)
	})
	r.DELETE("/api/files/plans/:id", func(c *gin.Context) {
		respondOK(c, application.DeleteFilePlan(c.Request.Context(), c.Param("id")))
	})
	r.POST("/api/files/plans/:id/run", func(c *gin.Context) {
		row, err := application.StartFileBackup(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	// check verifies the repository. readData is the share of stored data read
	// back, for example "5%".
	r.POST("/api/files/plans/:id/check", func(c *gin.Context) {
		var in struct {
			ReadData string `json:"readData"`
		}
		_ = c.ShouldBindJSON(&in)
		row, err := application.CheckFileRepository(c.Request.Context(), c.Param("id"), in.ReadData)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	// forget applies the plan's retention policy. A dry run reports what would
	// go; only dryRun=false removes snapshots, and prune is what frees space.
	r.POST("/api/files/plans/:id/forget", func(c *gin.Context) {
		var in struct {
			DryRun bool `json:"dryRun"`
			Prune  bool `json:"prune"`
		}
		_ = c.ShouldBindJSON(&in)
		row, err := application.ForgetFileSnapshots(c.Request.Context(), c.Param("id"), in.DryRun, in.Prune)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.GET("/api/files/snapshots", func(c *gin.Context) {
		rows, err := application.ListFileSnapshots(c.Request.Context())
		respond(c, rows, err)
	})
	r.POST("/api/files/snapshots/:id/cancel", func(c *gin.Context) {
		application.CancelFileRun(c.Param("id"))
		application.Audit(c.Request.Context(), "file_backup.cancel", c.Param("id"))
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	// diff reports what changed since an earlier snapshot, which is how a
	// later backup of an unchanged tree shows it added nothing.
	r.GET("/api/files/snapshots/:id/diff", func(c *gin.Context) {
		text, err := application.DiffFileSnapshots(c.Request.Context(), c.Param("id"), c.Query("base"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"diff": text})
	})
	r.POST("/api/files/snapshots/:id/restore", func(c *gin.Context) {
		var in app.FileRestoreRequest
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.StartFileRestore(c.Request.Context(), c.Param("id"), in)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	r.GET("/api/files/restores", func(c *gin.Context) {
		rows, err := application.ListFileRestores(c.Request.Context())
		respond(c, rows, err)
	})
	r.GET("/api/files/checks", func(c *gin.Context) {
		rows, err := application.ListFileChecks(c.Request.Context())
		respond(c, rows, err)
	})
	r.GET("/api/files/forgets", func(c *gin.Context) {
		rows, err := application.ListFileForgets(c.Request.Context())
		respond(c, rows, err)
	})

	r.GET("/api/ddl/runs", func(c *gin.Context) {
		rows, err := application.ListDDL(c.Request.Context())
		respond(c, rows, err)
	})
	r.GET("/api/ddl/runs/:id", func(c *gin.Context) {
		row, err := application.GetDDL(c.Request.Context(), c.Param("id"))
		respond(c, row, err)
	})
	r.POST("/api/ddl/runs", func(c *gin.Context) {
		var in app.DDLRun
		if !bindJSON(c, &in) {
			return
		}
		row, err := application.StartDDL(c.Request.Context(), in)
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	// cutover releases a copied table: the swap happens only after this call.
	r.POST("/api/ddl/runs/:id/cutover", func(c *gin.Context) {
		row, err := application.ReleaseCutover(c.Request.Context(), c.Param("id"))
		respond(c, row, err)
	})
	// rollback swaps a cut-over table back to the version it had before.
	r.POST("/api/ddl/runs/:id/rollback", func(c *gin.Context) {
		row, err := application.RollbackDDL(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeError(c, err)
			return
		}
		c.JSON(http.StatusAccepted, row)
	})
	// locks names what holds a database and what is queued for it.
	r.GET("/api/locks", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"lanes": application.LockSnapshot()})
	})
	r.GET("/api/ddl/runs/:id/stream", func(c *gin.Context) {
		conn, err := websocket.Accept(c.Writer, c.Request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := conn.CloseRead(c.Request.Context())
		events, unsubscribe := application.DDLEvents(c.Param("id"))
		defer unsubscribe()
		for {
			select {
			case <-ctx.Done():
				return
			case payload, ok := <-events:
				if !ok {
					return
				}
				writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				err := conn.Write(writeCtx, websocket.MessageText, payload)
				cancel()
				if err != nil {
					return
				}
			}
		}
	})
}

func bindJSON(c *gin.Context, dest any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	if err := c.ShouldBindJSON(dest); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	return true
}

func respond(c *gin.Context, body any, err error) {
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, body)
}

func respondOK(c *gin.Context, err error) {
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func writeError(c *gin.Context, err error) {
	status := http.StatusBadRequest
	if code := authStatus(err); code != 0 {
		status = code
	} else if strings.Contains(err.Error(), "not found") {
		status = http.StatusNotFound
	}
	c.JSON(status, gin.H{"error": err.Error()})
}
