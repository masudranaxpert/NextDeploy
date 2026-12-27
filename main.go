package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"panel/internal/agent"
	"panel/internal/db"
	"panel/internal/dockerapi"
	"panel/internal/handlers"
	"panel/internal/perflog"
	"panel/internal/phphosting"
	"panel/internal/sysinfo"
	"panel/internal/workspace"

	fws "github.com/gofiber/contrib/websocket"
	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/compress"
	"github.com/gofiber/fiber/v2/middleware/filesystem"
	"github.com/gofiber/fiber/v2/middleware/logger"
)

//go:embed all:web/dist
var webRoot embed.FS

// version is injected at build time via -ldflags "-X main.version=vX.Y.Z".
var version = "dev"

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "version" {
		fmt.Println(version)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "migrate" {
		runMigrateCLI(os.Args[2:])
		return
	}
	handlers.SetPanelVersion(version)
	log.Printf("NextDeploy panel starting (version=%s)", version)

	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "./data"
	}
	if err := os.MkdirAll(dataDir, 0750); err != nil {
		log.Fatal(err)
	}

	dbPath := filepath.Join(dataDir, "panel.db")
	database, err := db.Open(dbPath)
	if err != nil {
		log.Fatal(err)
	}
	defer database.Close()

	if err := database.ClaimOrphanedRegistries(context.Background()); err != nil {
		log.Printf("registry ownership migration: %v", err)
	}

	root := os.Getenv("WORKSPACES_ROOT")
	if root == "" {
		root = filepath.Join(dataDir, "workspaces")
	}
	if err := os.MkdirAll(root, 0750); err != nil {
		log.Fatal(err)
	}

	distFS, err := fs.Sub(webRoot, "web/dist")
	if err != nil {
		log.Fatal(err)
	}
	spaIndex, _ := fs.ReadFile(distFS, "index.html")

	app := fiber.New(panelFiberConfig())

	p := &handlers.Panel{
		DB:             database,
		Store:          workspace.NewStore(root),
		WorkspacesRoot: root,
		SPAIndexHTML:   spaIndex,
	}
	p.PHP = phphosting.NewManager(database, root)
	p.PHP.CgroupParent = p.UserCgroupParent
	p.Copilot = agent.NewManager(database, p.PHP, root)
	p.Copilot.SetDataDir(dataDir)
	p.Copilot.StartupPlugin(context.Background())
	// Site Traffic on the dashboard: Angie and Ferron report their request counters through their driver.
	sysinfo.SetProxyRequestsTotalFunc(p.ProxyRequestsTotal)
	p.StartTrafficCollector()
	dockerapi.StartOOMWatcher()
	// Initialize deployRuns map to prevent race condition
	p.InitDeployRuns()
	go p.InitBandwidthQoS()

	app.Use(perflog.Middleware())
	app.Use(func(c *fiber.Ctx) error {
		// Panel Traffic counts real work; the browser fetching the app's static files after a
		// reload or update is not.
		if path := c.Path(); !strings.HasPrefix(path, "/assets/") && path != "/favicon.ico" {
			sysinfo.RecordRequest()
		}
		return c.Next()
	})
	app.Use(p.SecurityHeadersMiddleware)
	// The server-wide body limit is 2 GiB for uploads and restores. Everything else, above all the
	// routes anyone can reach without logging in, only needs a small body.
	app.Use(func(c *fiber.Ctx) error {
		path := c.Path()
		public := strings.HasPrefix(path, "/webhooks/") || path == "/login" || path == "/setup"
		cl := c.Request().Header.ContentLength()
		if public && (cl > 5<<20 || cl < 0 && c.Method() != fiber.MethodGet && c.Method() != fiber.MethodHead) {
			return c.SendStatus(fiber.StatusRequestEntityTooLarge)
		}
		if cl > 64<<20 {
			for _, big := range []string{"upload", "restore", "archive", "import", "/migrate", "/files", "/backup", "/volumes", "workspace"} {
				if strings.Contains(path, big) {
					return c.Next()
				}
			}
			return c.SendStatus(fiber.StatusRequestEntityTooLarge)
		}
		return c.Next()
	})
	app.Use(compress.New())
	app.Use(logger.New(logger.Config{
		Next: func(c *fiber.Ctx) bool {
			// Suppress high-frequency polling from flooding stdout and Docker log buffers
			p := c.Path()
			return p == "/api/v1/metrics/history" || p == "/api/panel/version"
		},
		Format: "${green}[${time}]${reset} ${cyan}${status}${reset} ${magenta}${method}${reset} ${yellow}${path}${reset} ${white}${latency}${reset}\n",
	}))

	// Serve Vite hashed static assets from embedded web/dist
	if assetsFS, err := fs.Sub(distFS, "assets"); err == nil {
		app.Use("/assets", func(c *fiber.Ctx) error {
			rel := strings.TrimPrefix(c.Path(), "/assets/")
			if rel == "" || rel == c.Path() || strings.Contains(rel, "..") {
				c.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
				return c.Status(fiber.StatusNotFound).SendString("Not found")
			}
			fi, statErr := fs.Stat(assetsFS, rel)
			if statErr != nil || fi.IsDir() {
				c.Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
				return c.Status(fiber.StatusNotFound).SendString("Not found")
			}
			c.Set("Cache-Control", "public, max-age=31536000, immutable")
			return c.Next()
		})
		app.Use("/assets", gzipAssets(assetsFS))
		app.Use("/assets", filesystem.New(filesystem.Config{
			Root:   http.FS(assetsFS),
			Browse: false,
		}))
	}
	// Serve public root brand assets (icons, logos, favicons) directly from embedded web/dist
	app.Use(func(c *fiber.Ctx) error {
		p := strings.TrimPrefix(c.Path(), "/")
		if strings.HasPrefix(p, "nextdeploy") || strings.HasPrefix(p, "apple-touch") || p == "favicon.ico" {
			lookup := p
			data, err := fs.ReadFile(distFS, lookup)
			if err != nil && p == "favicon.ico" {
				lookup = "nextdeploy.ico"
				data, err = fs.ReadFile(distFS, lookup)
			}
			if err == nil {
				switch {
				case strings.HasSuffix(lookup, ".svg"):
					c.Set("Content-Type", "image/svg+xml")
				case strings.HasSuffix(lookup, ".png"):
					c.Set("Content-Type", "image/png")
				case strings.HasSuffix(lookup, ".ico"):
					c.Set("Content-Type", "image/x-icon")
				}
				c.Set("Cache-Control", "public, max-age=86400")
				return c.Send(data)
			}
		}
		return c.Next()
	})

	if err := p.SyncRootStackComposeOnStart(); err != nil {
		log.Printf("nextdeploy root compose sync skipped: %v", err)
	}
	// Wire the proxy engine (PHP hooks; Angie/Ferron render+apply the full config once).
	p.StartProxyRuntime()
	p.StartBackgroundJobs()
	go p.ReapplyUserCgroupLimitsOnStart()
	go p.ReapplyAppCgroupLimitsOnStart()
	go p.WarmUsage()
	go p.StartBackupWorker()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if p.PHP != nil {
			p.PHP.Reconcile(ctx)
		}
		p.ReconcileProxyRoutes(ctx)
		p.ReconcileAllAppSlotCompose(ctx)
	}()
	if p.PHP != nil {
		p.PHP.StartCronScheduler(context.Background())
		p.PHP.StartPMAJanitor(context.Background())
		p.PHP.StartSymlinkSweeper(context.Background())
		go p.AutoHealWordPressSitesOnStart()
	}

	// Auth routes (no session middleware)
	app.Get("/setup", p.SetupPage)
	app.Post("/setup", p.SetupPost)
	app.Get("/login", p.LoginPage)
	app.Post("/login", p.LoginPost)
	app.Post("/logout", p.Logout)
	app.Post("/webhooks/github/provider", p.ProviderGitHubWebhook)
	app.Post("/webhooks/github/:id", p.GitHubWebhook)
	app.Post("/webhooks/gitlab/:id", p.GitHubWebhook)
	app.Post("/webhooks/:id", p.GitHubWebhook)
	app.Get("/migrate/download/:token", p.MigrateDownload)
	app.Get("/api/panel/version", p.SPAVersion)

	// PHP sites: hand files written through the panel/API over to the site's UID.
	app.Use("/api/v1/apps/:id/files", p.PHPOwnershipMiddleware)
	app.Use("/api/v1/apps/:id/workspace/archive", p.PHPOwnershipMiddleware)
	app.Use("/api/v1/apps/:id/workspace/apply", p.PHPOwnershipMiddleware)

	// External HTTP REST API endpoints for workspace uploads & downloads
	app.Post("/api/v1/apps/:id/workspace/archive", p.APIAuthMiddleware, p.UploadWorkspaceArchive)
	app.Get("/api/v1/apps/:id/workspace/archive", p.APIAuthMiddleware, p.DownloadWorkspaceArchive)
	app.Post("/api/v1/apps/:id/workspace/apply", p.APIAuthMiddleware, p.APIAppWorkspaceApply)
	app.Get("/api/v1/metrics/history", p.APIAuthMiddleware, p.MetricsHistory)

	// CLI REST API — apps, compose, deploy, logs, exec, env, domains, manifest, sessions
	app.Get("/api/v1/apps", p.APIAuthMiddleware, p.APIAppsList)
	app.Post("/api/v1/apps", p.APIAuthMiddleware, p.APIAppCreate)
	app.Get("/api/v1/apps/:id", p.APIAuthMiddleware, p.APIAppGet)
	app.Delete("/api/v1/apps/:id", p.APIAuthMiddleware, p.APIAppDelete)
	app.Post("/api/v1/apps/:id/delete", p.APIAuthMiddleware, p.APIAppDelete)
	app.Get("/api/v1/apps/:id/manifest", p.APIAuthMiddleware, p.APIManifest)
	app.Get("/api/v1/apps/:id/compose", p.APIAuthMiddleware, p.APIAppComposeGet)
	app.Post("/api/v1/apps/:id/deploy", p.APIAuthMiddleware, p.APIAppDeploy)
	app.Post("/api/v1/apps/:id/stop", p.APIAuthMiddleware, p.APIAppStop)
	app.Post("/api/v1/apps/:id/restart", p.APIAuthMiddleware, p.APIAppRestart)
	app.Get("/api/v1/apps/:id/logs", p.APIAuthMiddleware, p.APIAppLogs)
	app.Get("/api/v1/apps/:id/deploy-logs", p.APIAuthMiddleware, p.APIAppDeployLogs)
	app.Post("/api/v1/apps/:id/exec", p.APIAuthMiddleware, p.APIAppExec)
	app.Get("/api/v1/apps/:id/env", p.APIAuthMiddleware, p.APIAppEnvList)
	app.Post("/api/v1/apps/:id/env", p.APIAuthMiddleware, p.APIAppEnvSet)
	app.Delete("/api/v1/apps/:id/env/:key", p.APIAuthMiddleware, p.APIAppEnvDelete)
	app.Delete("/api/v1/apps/:id/env", p.APIAuthMiddleware, p.APIAppEnvDelete)
	app.Post("/api/v1/apps/:id/env/unset", p.APIAuthMiddleware, p.APIAppEnvDelete)
	app.Get("/api/v1/apps/:id/domains", p.APIAuthMiddleware, p.APIAppDomainsList)
	app.Post("/api/v1/apps/:id/domains", p.APIAuthMiddleware, p.APIAppDomainAdd)
	app.Delete("/api/v1/apps/:id/domains", p.APIAuthMiddleware, p.APIAppDomainDelete)
	app.Delete("/api/v1/apps/:id/domains/:did", p.APIAuthMiddleware, p.APIAppDomainDelete)
	app.Get("/api/v1/apps/:id/files", p.APIAuthMiddleware, p.APIAppFilesList)
	app.Get("/api/v1/apps/:id/files/content", p.APIAuthMiddleware, p.APIAppFileContent)
	app.Post("/api/v1/apps/:id/files/content", p.APIAuthMiddleware, p.APIAppFileSave)
	app.Put("/api/v1/apps/:id/files/content", p.APIAuthMiddleware, p.APIAppFileSave)
	app.Delete("/api/v1/apps/:id/files", p.APIAuthMiddleware, p.APIAppFileDelete)
	app.Post("/api/v1/apps/:id/files/delete", p.APIAuthMiddleware, p.APIAppFileDelete)
	app.Get("/api/v1/apps/:id/git", p.APIAuthMiddleware, p.APIGitStatus)
	app.Post("/api/v1/apps/:id/git/connect", p.APIAuthMiddleware, p.APIGitConnect)
	app.Post("/api/v1/apps/:id/git/sync", p.APIAuthMiddleware, p.APIGitSync)
	app.Post("/api/v1/apps/:id/git/sync-mode", p.APIAuthMiddleware, p.APIAppGitSyncMode)
	app.Post("/api/v1/apps/:id/git/push", p.APIAuthMiddleware, p.APIGitPush)
	app.Delete("/api/v1/apps/:id/git", p.APIAuthMiddleware, p.APIGitDisconnect)
	app.Get("/api/v1/apps/:id/git/providers/:pid/repos", p.APIAuthMiddleware, p.AppGitProviderRepos)
	app.Get("/api/v1/apps/:id/git/providers/:pid/branches", p.APIAuthMiddleware, p.AppGitProviderBranches)
	app.Get("/api/v1/apps/:id/git/branches", p.APIAuthMiddleware, p.PublicGitRemoteBranches)
	app.Get("/api/v1/cli/whoami", p.APIAuthMiddleware, p.APICliWhoami)
	app.Get("/api/v1/cli/sessions", p.APIAuthMiddleware, p.APICliSessionsList)
	app.Post("/api/v1/cli/sessions", p.APIAuthMiddleware, p.APICliHeartbeat)
	app.Delete("/api/v1/cli/sessions/:id", p.APIAuthMiddleware, p.APICliSessionDelete)
	// CLI WebSockets (Terminal & Logs with Bearer / token authentication)
	app.Use("/api/v1/apps/:id/ws/terminal", p.WSUpgrade)
	app.Get("/api/v1/apps/:id/ws/terminal", p.APIAuthMiddleware, fws.New(p.TerminalWebSocket))
	app.Use("/api/v1/ws/host-terminal", p.WSUpgrade)
	app.Get("/api/v1/ws/host-terminal", p.APIAuthMiddleware, fws.New(p.VPSTerminalWebSocket))
	app.Use("/api/v1/apps/:id/ws/logs", p.WSUpgrade)
	app.Get("/api/v1/apps/:id/ws/logs", p.APIAuthMiddleware, fws.New(p.AppLogWebSocket))

	// CLI PHP Management API
	app.Get("/api/v1/php/sites", p.APIAuthMiddleware, p.APIPHPSitesList)
	app.Post("/api/v1/php/sites", p.APIAuthMiddleware, p.PHPCreateSite)
	app.Get("/api/v1/php/sites/:id", p.APIAuthMiddleware, p.APIPHPSiteGet)
	app.Post("/api/v1/php/sites/:id/settings", p.APIAuthMiddleware, p.PHPSiteSettings)
	app.Post("/api/v1/php/sites/:id/stop", p.APIAuthMiddleware, p.PHPSiteStop)
	app.Post("/api/v1/php/sites/:id/start", p.APIAuthMiddleware, p.PHPSiteStart)
	app.Post("/api/v1/php/sites/:id/restart", p.APIAuthMiddleware, p.PHPSiteRestart)
	app.Get("/api/v1/php/sites/:id/routing", p.APIAuthMiddleware, p.PHPRoutingGet)
	app.Post("/api/v1/php/sites/:id/routing", p.APIAuthMiddleware, p.PHPRoutingSave)
	app.Put("/api/v1/php/sites/:id/routing", p.APIAuthMiddleware, p.PHPRoutingSave)
	app.Post("/api/v1/php/sites/:id/routing/convert-htaccess", p.APIAuthMiddleware, p.PHPRoutingConvertHtaccess)
	app.Post("/api/v1/php/sites/:id/routing/scan-htaccess", p.APIAuthMiddleware, p.PHPRoutingScanHtaccess)
	app.Post("/api/v1/php/sites/:id/fix-permissions", p.APIAuthMiddleware, p.PHPSiteFixPermissions)
	app.Get("/api/v1/php/sites/:id/pma-url", p.APIAuthMiddleware, p.APIPHPPMAUrl)
	app.Get("/api/v1/php/sites/:id/databases", p.APIAuthMiddleware, p.APIPHPDatabasesList)
	app.Post("/api/v1/php/sites/:id/databases", p.APIAuthMiddleware, p.PHPDatabaseCreate)
	app.Delete("/api/v1/php/sites/:id/databases/:dbid", p.APIAuthMiddleware, p.PHPDatabaseDelete)
	app.Get("/api/v1/php/sites/:id/databases/:dbid/export", p.APIAuthMiddleware, p.PHPDatabaseExport)
	app.Post("/api/v1/php/sites/:id/databases/:dbid/import", p.APIAuthMiddleware, p.PHPDatabaseImport)
	app.Get("/api/v1/php/sites/:id/db-users", p.APIAuthMiddleware, p.APIPHPDBUsersList)
	app.Post("/api/v1/php/sites/:id/db-users", p.APIAuthMiddleware, p.PHPDBUserCreate)
	app.Post("/api/v1/php/sites/:id/db-users/:uid/grants", p.APIAuthMiddleware, p.PHPDBUserGrants)
	app.Post("/api/v1/php/sites/:id/db-users/:uid/password", p.APIAuthMiddleware, p.PHPDBUserPassword)
	app.Delete("/api/v1/php/sites/:id/db-users/:uid", p.APIAuthMiddleware, p.PHPDBUserDelete)
	app.Get("/api/v1/php/sites/:id/cron", p.APIAuthMiddleware, p.APIPHPCronList)
	app.Post("/api/v1/php/sites/:id/cron", p.APIAuthMiddleware, p.PHPCronCreate)
	app.Delete("/api/v1/php/sites/:id/cron/:jid", p.APIAuthMiddleware, p.PHPCronDelete)
	app.Post("/api/v1/php/sites/:id/cron/:jid/run", p.APIAuthMiddleware, p.PHPCronRun)
	app.Get("/api/v1/php/instance", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.PHPInstance)
	app.Post("/api/v1/php/instance/mysql", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.PHPMySQLAction)
	app.Post("/api/v1/php/instance/redis", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.PHPRedisAction)

	// CLI Volumes API
	app.Get("/api/v1/volumes", p.APIAuthMiddleware, p.APIVolumesList)
	app.Get("/api/v1/volumes/browse", p.APIAuthMiddleware, p.VolumeBrowse)
	app.Get("/api/v1/volumes/download", p.APIAuthMiddleware, p.VolumeDownload)
	app.Post("/api/v1/volumes/restore", p.APIAuthMiddleware, p.VolumeRestore)
	app.Get("/api/v1/volumes/restore/status", p.APIAuthMiddleware, p.VolumeRestoreStatus)
	app.Get("/api/v1/volumes/restore/status/:job", p.APIAuthMiddleware, p.VolumeRestoreStatus)
	app.Delete("/api/v1/volumes/:name", p.APIAuthMiddleware, p.APIVolumeRemove)
	app.Post("/api/v1/volumes/remove", p.APIAuthMiddleware, p.APIVolumeRemove)
	app.Post("/api/v1/volumes/prune", p.APIAuthMiddleware, p.APIVolumesPrune)

	// CLI Backups API
	app.Get("/api/v1/backups/destinations", p.APIAuthMiddleware, p.BackupDestinationsList)
	app.Post("/api/v1/backups/destinations", p.APIAuthMiddleware, p.BackupDestinationCreate)
	app.Post("/api/v1/backups/destinations/:id/test", p.APIAuthMiddleware, p.BackupDestinationTest)
	app.Delete("/api/v1/backups/destinations/:id", p.APIAuthMiddleware, p.BackupDestinationDelete)
	app.Get("/api/v1/backups/history", p.APIAuthMiddleware, p.APIBackupHistory)
	app.Post("/api/v1/backups/manual", p.APIAuthMiddleware, p.APIBackupManual)
	app.Get("/api/v1/backups/history/:id/log", p.APIAuthMiddleware, p.APIBackupHistoryLog)
	app.Post("/api/v1/backups/restore/:id", p.APIAuthMiddleware, p.APIBackupRestore)
	app.Get("/api/v1/backups/schedules", p.APIAuthMiddleware, p.APIBackupSchedulesList)
	app.Post("/api/v1/backups/schedules", p.APIAuthMiddleware, p.APIBackupScheduleCreate)
	app.Delete("/api/v1/backups/schedules/:id", p.APIAuthMiddleware, p.APIBackupScheduleDelete)

	// CLI Proxy API (routes open to users, reload/logs/status/options admin only)
	app.Get("/api/v1/proxy/routes", p.APIAuthMiddleware, p.CaddyRoutesList)
	app.Post("/api/v1/proxy/routes", p.APIAuthMiddleware, p.CaddyRouteSave)
	app.Post("/api/v1/proxy/routes/:id", p.APIAuthMiddleware, p.CaddyRouteSave)
	app.Put("/api/v1/proxy/routes/:id", p.APIAuthMiddleware, p.CaddyRouteSave)
	app.Post("/api/v1/proxy/routes/:id/toggle", p.APIAuthMiddleware, p.CaddyRouteToggle)
	app.Delete("/api/v1/proxy/routes/:id", p.APIAuthMiddleware, p.CaddyRouteDelete)
	app.Post("/api/v1/proxy/reload", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.APIProxyReload)
	app.Get("/api/v1/proxy/logs", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.CaddyLogs)
	app.Get("/api/v1/proxy/status", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ProxyOverview)
	app.Get("/api/v1/proxy/options", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.CaddyOptionsGet)
	app.Post("/api/v1/proxy/options", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ProxyOptionsSave)
	app.Get("/api/v1/proxy/engine", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ProxyEngineStatus)
	app.Post("/api/v1/proxy/preflight", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ProxyPreflight)
	app.Post("/api/v1/proxy/switch", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ProxySwitch)

	// Requests per site over the last hour (Traffic page). Users see only their own sites.
	app.Get("/api/v1/traffic", p.APIAuthMiddleware, p.TrafficSummary)
	// Optional AI plugin: install / update / remove the omp engine.
	app.Get("/api/v1/ai/plugin", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.AIPluginStatus)
	app.Post("/api/v1/ai/plugin/enable", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.AIPluginEnable)
	app.Post("/api/v1/ai/plugin/update", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.AIPluginUpdate)
	app.Post("/api/v1/ai/plugin/disable", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.AIPluginDisable)
	app.Post("/api/v1/ai/plugin/clean-antigravity", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.AIPluginCleanAntigravity)
	// AI Copilot (omp RPC headless harness)
	app.Get("/api/v1/copilot/status", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotStatus)
	app.Get("/api/v1/copilot/stream", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotStream)
	app.Post("/api/v1/copilot/prompt", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotPrompt)
	app.Post("/api/v1/copilot/confirm", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotConfirm)
	app.Post("/api/v1/copilot/abort", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotAbort)
	app.Post("/api/v1/copilot/mode", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSetMode)
	app.Get("/api/v1/copilot/models", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetModels)
	app.Post("/api/v1/copilot/models", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSetModel)
	app.Get("/api/v1/copilot/providers", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetProviders)
	app.Post("/api/v1/copilot/providers", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSaveProviders)
	app.Get("/api/v1/copilot/secrets", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetSecrets)
	app.Post("/api/v1/copilot/secrets", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSaveSecret)
	app.Delete("/api/v1/copilot/secrets/:name", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotDeleteSecret)
	app.Post("/api/v1/copilot/login", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotStartLogin)
	app.Post("/api/v1/copilot/input", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSubmitInput)
	app.Post("/api/v1/copilot/thinking", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSetThinking)
	app.Get("/api/v1/copilot/thinking/levels", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetThinkingLevels)
	app.Get("/api/v1/copilot/commands", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetCommands)
	app.Get("/api/v1/copilot/workdir", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetWorkDir)
	app.Post("/api/v1/copilot/workdir", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSetWorkDir)
	app.Post("/api/v1/copilot/session/new", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotNewSession)
	app.Post("/api/v1/copilot/compact", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotCompact)
	app.Get("/api/v1/copilot/stats", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotStats)
	app.Post("/api/v1/copilot/queue", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotQueue)
	app.Post("/api/v1/copilot/queue/remove", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotQueueRemove)
	app.Post("/api/v1/copilot/queue/promote", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotQueuePromote)
	app.Post("/api/v1/copilot/queue/deliver", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotQueueDeliver)
	app.Get("/api/v1/copilot/settings", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetSettings)
	app.Post("/api/v1/copilot/settings", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSetSettings)
	app.Get("/api/v1/copilot/accounts", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotGetAccounts)
	app.Get("/api/v1/copilot/files", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotFiles)
	app.Get("/api/v1/copilot/sessions", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotListSessions)
	app.Get("/api/v1/copilot/sessions/history", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSessionHistory)
	app.Post("/api/v1/copilot/sessions/open", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotOpenSession)
	app.Delete("/api/v1/copilot/sessions", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotDeleteSession)
	app.Get("/api/v1/copilot/history", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotHistory)
	app.Get("/api/v1/copilot/subagents", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSubagents)
	app.Post("/api/v1/copilot/subagents/cancel", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotCancelSubagent)
	app.Post("/api/v1/copilot/upload", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotUpload)
	app.Post("/api/v1/copilot/answers", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotAnswers)
	app.Post("/api/v1/copilot/form", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotSubmitForm)
	app.Post("/api/v1/copilot/fork", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotFork)
	app.Post("/api/v1/copilot/handoff", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotHandoff)
	app.Get("/api/v1/copilot/export", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotExport)
	app.Post("/api/v1/copilot/logout", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RequireAIMiddleware, p.CopilotLogout)

	// CLI System & Health API
	app.Get("/api/v1/system/top", p.APIAuthMiddleware, p.APISystemTop)
	app.Get("/api/v1/system/stats", p.APIAuthMiddleware, p.APISystemTop)
	app.Get("/api/v1/system/version", p.APIAuthMiddleware, p.APISystemVersion)
	app.Post("/api/v1/system/update", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.APISystemUpdate)
	app.Get("/api/v1/system/update/status", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.APISystemUpdateStatus)
	app.Post("/api/v1/system/cleanup", p.APIAuthMiddleware, p.APISystemCleanup)
	app.Post("/api/v1/system/exec", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.APISystemExec)
	app.Get("/api/v1/admin/users", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.APIAdminUsersList)
	app.Get("/api/v1/system/audit-logs", p.APIAuthMiddleware, p.AuditLogsPageOrJSON)

	// Edge Shield Node integration endpoints (token-authenticated)
	app.Post("/api/v1/edge/register", p.EdgeRegister)
	app.Get("/api/v1/edge/routes", p.EdgeRoutes)
	app.Post("/api/v1/edge/status", p.EdgeStatus)
	app.Post("/api/v1/edge/unregister", p.EdgeUnregister)
	app.Get("/api/v1/edge/verify-domain", p.EdgeVerifyDomain)
	app.Get("/api/v1/edge/setup.sh", p.GetEdgeShieldSetupScript)
	app.Get("/api/v1/edge/origin-ca.crt", p.GetOriginCaddyRootCA)
	app.Get("/api/v1/edge/uninstall.sh", p.GetEdgeShieldUninstallScript)
	app.Post("/api/v1/edge/shield-heartbeat", p.EdgeShieldHeartbeat)
	app.Get("/api/v1/edge/shield-heartbeat", p.EdgeShieldHeartbeat)

	// Session authentication middleware for panel routes
	app.Use(p.AuthMiddleware)

	// Unified SPA bootstrap JSON endpoint
	app.Get("/api/panel/bootstrap", p.SPABootstrap)

	app.Use("/apps/:id", p.AppAccessMiddleware)
	app.Use("/monitor", p.RequireAdminMiddleware)
	app.Use("/terminal", p.RequireAdminMiddleware)
	app.Use("/nextdeploy", p.RequireAdminMiddleware)
	app.Use("/caddy/config", p.RequireAdminMiddleware)
	app.Use("/caddy/container", p.RequireAdminMiddleware)
	app.Use("/caddy/logs", p.RequireAdminMiddleware)
	app.Use("/caddy/overview", p.RequireAdminMiddleware)
	app.Use("/caddy/options", p.RequireAdminMiddleware)
	// Proxy routes are multi-tenant (users manage their own routes): register them before the
	// admin-only /proxy prefix guard so non-admin users are not rejected with 403.
	app.Get("/proxy/routes", p.CaddyRoutesList)
	app.Post("/proxy/routes", p.CaddyRouteSave)
	app.Post("/proxy/routes/:id", p.CaddyRouteSave)
	app.Post("/proxy/routes/:id/toggle", p.CaddyRouteToggle)
	app.Post("/proxy/routes/:id/delete", p.CaddyRouteDelete)
	app.Use("/proxy", p.RequireAdminMiddleware)
	app.Use("/proxy-options", p.RequireAdminMiddleware)
	app.Use("/migrate", p.RequireAdminMiddleware)
	app.Use("/users", p.RequireAdminMiddleware)
	app.Use("/settings", p.RequireAdminMiddleware)
	app.Use("/php-instance", p.RequireAdminMiddleware)
	app.Use("/shield-proxies", p.RequireAdminMiddleware)
	app.Use("/apps/:id/files", p.PHPOwnershipMiddleware)
	app.Use("/apps/:id/upload", p.PHPOwnershipMiddleware)
	app.Use("/apps/:id/upload-zip", p.PHPOwnershipMiddleware)

	app.Get("/", p.ServeSPA)
	app.Get("/overview", p.ServeSPA)
	app.Get("/monitor", p.ServeSPA)
	app.Use("/monitor/ws", p.WSUpgrade)
	app.Get("/monitor/ws", fws.New(p.MonitorWebSocket))
	app.Get("/terminal", p.ServeSPA)
	app.Use("/terminal/ws", p.WSUpgrade)
	app.Get("/terminal/ws", fws.New(p.VPSTerminalWebSocket))
	app.Get("/nextdeploy", p.ServeSPA)
	app.Get("/nextdeploy/apply-status", p.NextDeployApplyStatus)
	app.Get("/containers", p.ServeSPA)
	app.Get("/images", p.ServeSPA)
	app.Get("/volumes", p.ServeSPA)
	app.Get("/volumes/browse", p.VolumeBrowse)
	app.Get("/volumes/download", p.VolumeDownload)
	app.Get("/volumes/restore/status", p.RequireAdminMiddleware, p.VolumeRestoreStatus)
	app.Post("/volumes/restore", p.RequireAdminMiddleware, p.VolumeRestore)
	app.Post("/volumes/remove", p.GlobalVolumeRemove)
	app.Post("/images/remove", p.GlobalImageRemove)
	app.Post("/images/prune", p.RequireAdminMiddleware, p.GlobalImagePrune)
	app.Post("/containers/restart", p.GlobalContainerRestart)
	app.Post("/containers/remove", p.GlobalContainerRemove)
	app.Post("/containers/remove-selected", p.GlobalContainerRemoveSelected)
	app.Post("/containers/prune", p.RequireAdminMiddleware, p.GlobalContainerPrune)
	app.Post("/settings/cleanup/run", p.RequireAdminMiddleware, p.ManualCleanupRun)
	app.Post("/settings/tmp/clean", p.RequireAdminMiddleware, p.TempCleanupRun)
	app.Get("/settings/tmp/info", p.RequireAdminMiddleware, p.TempCleanupInfo)
	app.Get("/settings/audit-logs", p.RequireAdminMiddleware, p.AuditLogsPageOrJSON)
	app.Get("/api/audit-logs", p.AuditLogsPageOrJSON) // scoped per user inside the handler
	app.Get("/migrate", p.ServeSPA)
	app.Post("/migrate/export", p.MigrateExportStart)
	app.Get("/migrate/exports/:id/status", p.MigrateExportStatus)
	app.Post("/migrate/exports/:id/delete", p.MigrateExportDelete)
	app.Get("/migrate/estimate", p.MigrateEstimate)
	app.Post("/migrate/import-upload", p.RequireAdminMiddleware, p.MigrateImportUpload)
	app.Get("/migrate/import/status", p.RequireAdminMiddleware, p.MigrateImportStatus)
	app.Post("/api/v1/migrate/import", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.MigrateImportUpload)
	app.Get("/settings", p.RequireAdminMiddleware, p.SettingsPageOrJSON)
	app.Get("/api/v1/settings", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.SettingsPageOrJSON)
	app.Post("/settings", p.RequireAdminMiddleware, p.SettingsSave)
	app.Post("/api/v1/settings", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.SettingsSave)
	app.Get("/shield-proxies", p.RequireAdminMiddleware, p.ServeSPA)
	app.Get("/api/v1/shield-nodes", p.APIAuthMiddleware, p.ListShieldNodes)
	app.Post("/api/v1/shield-nodes", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.CreateShieldNode)
	app.Put("/api/v1/shield-nodes/:id", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.UpdateShieldNode)
	app.Delete("/api/v1/shield-nodes/:id", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.DeleteShieldNode)
	app.Post("/api/v1/shield-nodes/:id/test", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.TestShieldNode)
	app.Post("/api/v1/shield-nodes/:id/reassign", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ReassignShieldNodeDomains)
	app.Post("/api/v1/shield-nodes/:id/rotate-token", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RotateShieldNodeToken)
	app.Get("/api/v1/shield-nodes/:id/cf-check", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ShieldNodeCFCheck)
	app.Get("/api/v1/shield/nodes", p.APIAuthMiddleware, p.ListShieldNodes)
	app.Post("/api/v1/shield/nodes", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.CreateShieldNode)
	app.Put("/api/v1/shield/nodes/:id", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.UpdateShieldNode)
	app.Delete("/api/v1/shield/nodes/:id", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.DeleteShieldNode)
	app.Post("/api/v1/shield/nodes/:id/test", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.TestShieldNode)
	app.Post("/api/v1/shield/nodes/:id/reassign", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ReassignShieldNodeDomains)
	app.Post("/api/v1/shield/nodes/:id/rotate-token", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.RotateShieldNodeToken)
	app.Get("/api/v1/shield/nodes/:id/cf-check", p.APIAuthMiddleware, p.RequireAdminMiddleware, p.ShieldNodeCFCheck)
	app.Get("/registries", p.ServeSPA)
	app.Post("/registries", p.AddRegistry)
	app.Post("/registries/:id/delete", p.DeleteRegistry)
	app.Get("/cli-sessions", p.CLISessionsPage)
	app.Post("/cli-sessions/tokens", p.CreateCLITokenPost)
	app.Post("/cli-sessions/tokens/:id/delete", p.DeleteCLITokenPost)
	app.Post("/cli-sessions/tokens/:id/toggle-reveal", p.ToggleCLITokenEnvRevealPost)
	app.Post("/cli-sessions/tokens/:id/toggle-container-exec", p.ToggleCLITokenContainerExecPost)
	app.Post("/cli-sessions/tokens/:id/toggle-exec", p.ToggleCLITokenServerExecPost)
	app.Post("/cli-sessions/tokens/:id/toggle-app-delete", p.ToggleCLITokenAppDeletePost)
	app.Get("/apps", p.ServeSPA)
	app.Post("/apps", p.CreateApp)
	// These URLs only accept POST (form upload). GET from the address bar redirects to Files tab.
	app.Get("/apps/:id/upload-zip", func(c *fiber.Ctx) error {
		return c.Redirect(fmt.Sprintf("/apps/%s?tab=files", c.Params("id")))
	})
	app.Get("/apps/:id/upload", func(c *fiber.Ctx) error {
		return c.Redirect(fmt.Sprintf("/apps/%s?tab=files", c.Params("id")))
	})
	app.Get("/apps/:id/compose-view", p.ComposeFileView)
	app.Get("/apps/:id/file", p.WorkspaceFile)
	app.Get("/apps/:id/files/tree", p.WorkspaceFilesTree)
	app.Get("/apps/:id/files/blob", p.WorkspaceFilesBlob)
	app.Post("/apps/:id/files/save", p.WorkspaceFileSave)
	app.Get("/apps/:id/files/download-zip", p.WorkspaceFilesDownloadZip)
	app.Get("/apps/:id/git/tree", p.GitRepoTree)
	app.Get("/apps/:id/git/blob", p.GitRepoBlob)
	app.Get("/apps/:id/git/raw", p.GitRepoRaw)
	app.Post("/apps/:id/git", p.GitConfigSave)
	app.Post("/apps/:id/git/delete", p.GitConfigDelete)
	app.Post("/apps/:id/git/sync", p.GitSync)
	app.Post("/apps/:id/files/create", p.BrowseCreate)
	app.Post("/apps/:id/files/delete", p.BrowseDelete)
	app.Post("/apps/:id/files/rename", p.BrowseRename)
	app.Post("/apps/:id/files/upload", p.BrowseUpload)
	app.Post("/apps/:id/files/url-upload", p.BrowseUrlUpload)
	app.Post("/apps/:id/files/move", p.BrowseMove)
	app.Post("/apps/:id/files/copy", p.BrowseCopy)
	app.Post("/apps/:id/files/mkdir", p.BrowseMkdir)
	app.Post("/apps/:id/files/chmod", p.BrowseChmod)
	app.Post("/apps/:id/files/zip", p.BrowseZip)
	app.Post("/apps/:id/files/unzip", p.BrowseUnzip)
	app.Get("/apps/:id/partials/deploy-progress", p.DeployProgressPartial)
	app.Get("/apps/:id/logs", p.AppLogsREST)
	app.Use("/apps/:id/ws/logs", p.WSUpgrade)
	app.Get("/apps/:id/ws/logs", fws.New(p.AppLogWebSocket))
	app.Post("/apps/:id/exec", p.AppExec)
	app.Use("/apps/:id/ws/terminal", p.WSUpgrade)
	app.Get("/apps/:id/ws/terminal", fws.New(p.TerminalWebSocket))
	app.Post("/apps/:id/deploy-logs/clear", p.ClearDeployLogs)
	app.Get("/apps/:id/deploy-logs/:logId", p.DeployLogGet)
	app.Post("/apps/:id/deploy-logs/:logId/delete", p.DeployLogDelete)
	app.Post("/apps/:id/deploy-logs/:logId/rollback", p.RollbackDeployment)
	app.Post("/apps/:id/deployments/:depId/rollback", p.RollbackDeployment)
	app.Post("/apps/:id/slots/pin", p.PinSlot)
	app.Post("/apps/:id/slots/promote", p.PromoteSlot)
	// DELETE is POST-only; GET from the address bar redirects (avoids blank / confused responses).
	app.Get("/apps/:id/delete", func(c *fiber.Ctx) error {
		return c.Redirect("/apps", fiber.StatusFound)
	})
	// Register after all /apps/:id/... subpaths so :id is not swallowed by a shorter route.
	app.Get("/apps/:id", p.ServeSPA)
	app.Post("/apps/:id/upload-zip", p.UploadZip)
	app.Post("/apps/:id/upload", p.UploadFile)
	app.Post("/apps/:id/compose/up", p.ComposeUp)
	app.Post("/apps/:id/compose/down", p.ComposeDown)
	app.Post("/apps/:id/compose/restart", p.ComposeRestart)
	app.Post("/apps/:id/compose/redeploy", p.ComposeRedeploy)
	app.Post("/apps/:id/compose-file", p.SaveAppCompose)
	app.Post("/apps/:id/env", p.SaveAppEnv)
	app.Post("/apps/:id/delete", p.DeleteApp)
	app.Post("/apps/:id/collaborators", p.AddCollaborator)
	app.Post("/apps/:id/collaborators/:uid/delete", p.DeleteCollaborator)
	app.Post("/apps/:id/transfer", p.TransferAppOwnership)
	app.Get("/apps/:id/limits", p.AppLimitsGet)
	app.Post("/apps/:id/limits", p.AppLimitsSet)
	app.Post("/apps/:id/containers/start", p.ContainerStartOp)
	app.Post("/apps/:id/containers/stop", p.ContainerStopOp)
	app.Post("/apps/:id/containers/restart", p.ContainerRestartOp)
	app.Post("/apps/:id/containers/remove", p.ContainerRemoveOp)
	app.Post("/apps/:id/containers/remove-selected", p.ContainerRemoveSelectedOp)

	// Domains (Caddy routing per app)
	app.Post("/apps/:id/domains", p.AppDomainCreate)
	app.Post("/apps/:id/domains/:did/edit", p.AppDomainEdit)
	app.Post("/apps/:id/domains/:did/delete", p.AppDomainDelete)
	app.Post("/apps/:id/domains/:did/primary", p.AppDomainSetPrimary)
	app.Post("/apps/:id/preview", p.AppPreviewSave)
	app.Get("/apps/:id/domains/:did/labels", p.AppDomainLabels)
	app.Get("/apps/:id/domains/:did/config", p.AppDomainProxyConfig)
	app.Get("/apps/:id/domains/:did/dns-check", p.AppDomainDNSCheck)

	// PHP hosting
	app.Get("/php", func(c *fiber.Ctx) error {
		return c.Redirect("/php-sites", fiber.StatusFound)
	})
	app.Get("/php-sites", p.ServeSPA)
	app.Get("/php-instance", p.RequireAdminMiddleware, p.ServeSPA)
	app.Get("/api/php/status", p.PHPStatus)
	app.Get("/api/php/instance", p.RequireAdminMiddleware, p.PHPInstance)
	app.Post("/api/php/instance/module", p.RequireAdminMiddleware, p.PHPSetModule)
	app.Post("/api/php/instance/mysql", p.RequireAdminMiddleware, p.PHPMySQLAction)
	app.Post("/api/php/instance/redis", p.RequireAdminMiddleware, p.PHPRedisAction)
	app.Post("/api/php/instance/versions", p.RequireAdminMiddleware, p.PHPVersionAction)
	app.Get("/api/php/instance/versions/:version/build", p.RequireAdminMiddleware, p.PHPBuildStatus)
	app.Post("/api/php/instance/containers/restart", p.RequireAdminMiddleware, p.PHPRestartContainer)
	app.Post("/api/php/instance/settings", p.RequireAdminMiddleware, p.PHPInstanceSettings)
	app.Post("/api/php/instance/user-limits", p.RequireAdminMiddleware, p.PHPUserLimits)
	app.Post("/api/php/sites", p.PHPCreateSite)
	app.Get("/apps/:id/php", p.PHPSiteDetail)
	app.Post("/apps/:id/php/settings", p.PHPSiteSettings)
	app.Post("/apps/:id/php/stop", p.PHPSiteStop)
	app.Post("/apps/:id/php/start", p.PHPSiteStart)
	app.Post("/apps/:id/php/restart", p.PHPSiteRestart)
	app.Get("/apps/:id/php/routing", p.PHPRoutingGet)
	app.Post("/apps/:id/php/routing", p.PHPRoutingSave)
	app.Post("/apps/:id/php/routing/convert-htaccess", p.PHPRoutingConvertHtaccess)
	app.Post("/apps/:id/php/routing/scan-htaccess", p.PHPRoutingScanHtaccess)
	app.Post("/apps/:id/php/purge-cache", p.PHPPurgeCache)
	app.Post("/apps/:id/php/fix-permissions", p.PHPSiteFixPermissions)
	app.Get("/apps/:id/php/provision", p.PHPSiteProvision)
	app.Get("/apps/:id/php/logs", p.PHPLogs)
	app.Post("/apps/:id/php/databases", p.PHPDatabaseCreate)
	app.Post("/apps/:id/php/db-users", p.PHPDBUserCreate)
	app.Post("/apps/:id/php/db-users/:uid/grants", p.PHPDBUserGrants)
	app.Post("/apps/:id/php/db-users/:uid/password", p.PHPDBUserPassword)
	app.Post("/apps/:id/php/db-users/:uid/delete", p.PHPDBUserDelete)
	app.Post("/apps/:id/php/databases/:dbid/delete", p.PHPDatabaseDelete)
	app.Get("/apps/:id/php/databases/:dbid/export", p.PHPDatabaseExport)
	app.Post("/apps/:id/php/databases/:dbid/import", p.PHPDatabaseImport)
	app.Post("/apps/:id/php/pma/open", p.PHPPMAOpen)
	app.Get("/apps/:id/php/security", p.PHPSecurityGet)
	app.Post("/apps/:id/php/security", p.PHPSecuritySave)
	app.Post("/api/php/instance/pma", p.RequireAdminMiddleware, p.PHPPMAAction)
	app.Post("/api/php/instance/pma/open", p.RequireAdminMiddleware, p.PHPPMAOpenAll)
	app.All("/phpmyadmin", p.PMAProxy)
	app.All("/phpmyadmin/*", p.PMAProxy)
	app.Post("/apps/:id/php/cron", p.PHPCronCreate)
	app.Post("/apps/:id/php/cron/:jid", p.PHPCronUpdate)
	app.Post("/apps/:id/php/cron/:jid/delete", p.PHPCronDelete)
	app.Post("/apps/:id/php/cron/:jid/run", p.PHPCronRun)

	// Caddy global management
	app.Get("/caddy", p.ServeSPA)
	app.Get("/proxy-options", p.ServeSPA)
	app.Get("/proxy-routes", p.ServeSPA)
	app.Get("/proxy", p.ServeSPA)
	app.Get("/audit-logs", p.ServeSPA)
	app.Post("/caddy/config", p.CaddySaveConfig)
	app.Post("/caddy/container", p.CaddyContainerAction)
	app.Get("/caddy/logs", p.CaddyLogs)
	app.Get("/caddy/overview", p.CaddyOverview)
	app.Get("/caddy/options", p.CaddyOptionsGet)
	app.Post("/caddy/options", p.CaddyOptionsSave)
	app.Get("/caddy/routes", p.CaddyRoutesList)
	app.Post("/caddy/routes", p.CaddyRouteSave)
	app.Post("/caddy/routes/:id", p.CaddyRouteSave)
	app.Post("/caddy/routes/:id/toggle", p.CaddyRouteToggle)
	app.Post("/caddy/routes/:id/delete", p.CaddyRouteDelete)
	// Engine-neutral proxy management (Caddy / Angie / Ferron); admin-only via the /proxy guard.
	app.Get("/proxy/engine", p.ProxyEngineStatus)
	app.Post("/proxy/preflight", p.ProxyPreflight)
	app.Post("/proxy/switch", p.ProxySwitch)
	app.Get("/proxy/overview", p.ProxyOverview)
	app.Get("/proxy/logs", p.CaddyLogs)
	app.Post("/proxy/container", p.CaddyContainerAction)
	app.Post("/proxy/config", p.ProxySaveConfig)
	app.Get("/proxy/options", p.CaddyOptionsGet)
	app.Post("/proxy/options", p.ProxyOptionsSave)
	app.Post("/nextdeploy/panel", p.SaveNextDeployPanelConfig)
	app.Post("/nextdeploy/shared-volumes", p.SaveNextDeploySharedVolumes)

	// Git providers (GitHub App + GitLab OAuth only — no manual token POST)
	app.Get("/git", p.ServeSPA)
	app.Post("/git/github/start", p.GitHubAppManifestStart)
	app.Get("/git/github/callback", p.GitHubAppManifestCallback)
	app.Get("/git/github/setup", p.GitHubAppSetup)
	app.Get("/git/:pid/github/install", p.GitHubProviderInstall)
	app.Post("/git/:pid/github/refresh-installation", p.GitHubProviderRefreshInstall)
	app.Post("/git/gitlab/start", p.GitLabOAuthStart)
	app.Get("/git/gitlab/callback", p.GitLabOAuthCallback)
	app.Get("/git/providers", p.APIAuthMiddleware, p.GitProvidersList)
	app.Get("/api/v1/git/providers", p.APIAuthMiddleware, p.GitProvidersList)
	app.Post("/git/providers", p.APIAuthMiddleware, p.GitProviderCreate)
	app.Post("/api/v1/git/providers", p.APIAuthMiddleware, p.GitProviderCreate)
	app.Post("/git/:pid/update", p.GitProviderUpdate)
	app.Post("/api/v1/git/providers/:pid", p.APIAuthMiddleware, p.GitProviderUpdate)
	app.Post("/git/:pid/delete", p.GitProviderDelete)
	app.Post("/api/v1/git/providers/:pid/delete", p.APIAuthMiddleware, p.GitProviderDelete)
	app.Get("/api/v1/git/webhooks", p.APIAuthMiddleware, p.APIWebhookDeliveries)
	app.Get("/git/webhooks", p.APIAuthMiddleware, p.APIWebhookDeliveries)

	// App source type switching
	app.Post("/apps/:id/switch-source", p.AppSwitchSource)
	app.Post("/apps/:id/git-sync", p.AppGitSyncToggle)
	app.Get("/apps/:id/git/providers/:pid/repos", p.AppGitProviderRepos)
	app.Get("/apps/:id/git/providers/:pid/branches", p.AppGitProviderBranches)
	app.Get("/apps/:id/git/remote-branches", p.PublicGitRemoteBranches)

	// User management
	app.Get("/users", p.ServeSPA)
	app.Post("/users", p.UserCreate)
	app.Get("/users/:id/edit", p.ServeSPA)
	app.Post("/users/:id/delete", p.UserDelete)
	app.Post("/users/:id/password", p.UserChangePassword)
	app.Post("/users/:id/role", p.UserChangeRole)
	app.Post("/users/:id/status", p.UserChangeStatus)
	app.Post("/users/:id/limits", p.UserChangeLimits)

	// Backup destinations
	app.Get("/backup", p.ServeSPA)
	app.Get("/backup/destinations", p.BackupDestinationsList)
	app.Post("/backup/destinations", p.BackupDestinationCreate)
	app.Post("/backup/destinations/:id/delete", p.BackupDestinationDelete)
	app.Post("/backup/destinations/:id/test", p.BackupDestinationTest)
	app.Get("/backup/gdrive/auth-url", p.BackupGDriveOAuthURL)
	app.Get("/backup/gdrive/quick-auth-url", p.BackupGDriveQuickAuthURL)
	app.Post("/backup/gdrive/exchange", p.BackupGDriveExchangeCode)
	app.Get("/backup/gdrive/callback", p.BackupGDriveCallback)

	// App backup operations
	app.Post("/apps/:id/backup/:destid", p.AppBackupManual)
	app.Get("/apps/:id/backup/history", p.AppBackupHistory)
	app.Get("/apps/:id/backup/history/:historyid/log", p.AppBackupHistoryLog)
	app.Get("/apps/:id/backup/history/:historyid/drivelink", p.AppBackupDriveLink)
	app.Get("/apps/:id/backup/restore-status", p.AppBackupRestoreStatus)
	app.Post("/apps/:id/backup/restore/:historyid", p.AppBackupRestore)
	app.Post("/apps/:id/backup/schedule/:scheduleid/edit", p.AppBackupScheduleUpdate)
	app.Post("/apps/:id/backup/schedule/:destid", p.AppBackupScheduleCreate)
	app.Get("/apps/:id/backup/schedules", p.AppBackupScheduleList)
	app.Post("/apps/:id/backup/schedule/:scheduleid/toggle", p.AppBackupScheduleToggle)
	app.Post("/apps/:id/backup/schedule/:scheduleid/delete", p.AppBackupScheduleDelete)

	// SPA Fallback: for any unhandled GET request that is not an API or asset route, serve the SPA
	app.Use(func(c *fiber.Ctx) error {
		if c.Method() == fiber.MethodGet && !strings.HasPrefix(c.Path(), "/api/") && !strings.HasPrefix(c.Path(), "/assets/") {
			return p.ServeSPA(c)
		}
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "Not found"})
	})

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log.Printf("listening on %s data=%s workspaces=%s", addr, dataDir, root)
	log.Fatal(app.Listen(addr))
}

func panelFiberConfig() fiber.Config {
	return fiber.Config{
		AppName:                      "NextDeploy",
		ServerHeader:                 "NextDeploy",
		BodyLimit:                    2 * 1024 * 1024 * 1024, // 2 GiB (keep in sync with handlers.maxVolumeRestoreBytes)
		StreamRequestBody:            true,
		DisablePreParseMultipartForm: true,
		IdleTimeout:                  2 * time.Minute, // drop idle keep-alive connections; uploads are not cut short
		ProxyHeader:                  fiber.HeaderXForwardedFor,
		EnableTrustedProxyCheck:      true,
		EnableIPValidation:           true,
		TrustedProxies: []string{
			"127.0.0.1",
			"::1",
			"10.0.0.0/8",
			"172.16.0.0/12",
			"192.168.0.0/16",
			"fc00::/7",
		},
	}
}
