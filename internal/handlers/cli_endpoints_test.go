package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"panel/internal/db"
	"panel/internal/workspace"

	"github.com/gofiber/fiber/v2"
)

func TestCLIEndpoints_BackupsAndProxy(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "cli_test_*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	store, err := db.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer store.Close()

	wsStore := workspace.NewStore(tmpDir)
	p := &Panel{
		DB:             store,
		Store:          wsStore,
		WorkspacesRoot: tmpDir,
	}

	ctx := context.Background()
	adminID, err := store.CreateUser(ctx, "cliadmin", "hash", db.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser failed: %v", err)
	}

	rawToken, _, err := store.CreateAPIToken(ctx, adminID, "CLI Admin Token", "cli", nil, true, true, true, true)
	if err != nil {
		t.Fatalf("CreateAPIToken failed: %v", err)
	}

	appID := "cli-app"
	if err := store.CreateApp(ctx, appID, "CLI App", adminID); err != nil {
		t.Fatalf("CreateApp failed: %v", err)
	}

	destID, err := store.CreateBackupDestination(ctx, &adminID, "Test Dest", "s3", `{"bucket":"test"}`)
	if err != nil {
		t.Fatalf("CreateBackupDestination failed: %v", err)
	}

	schedID, err := store.CreateBackupSchedule(ctx, appID, destID, "app", "", "0 2 * * *", 7, false)
	if err != nil {
		t.Fatalf("CreateBackupSchedule failed: %v", err)
	}

	histID, err := store.CreateBackupHistory(ctx, appID, destID, "app", "backup-1.tar.gz", "success", "", 1024)
	if err != nil {
		t.Fatalf("CreateBackupHistory failed: %v", err)
	}
	_ = store.UpdateBackupHistoryStatusWithLog(ctx, histID, "completed", "", "Test backup finished successfully")

	app := fiber.New()
	app.Get("/api/v1/backups/history/:id/log", p.APIAuthMiddleware, p.APIBackupHistoryLog)
	app.Delete("/api/v1/backups/schedules/:id", p.APIAuthMiddleware, p.APIBackupScheduleDelete)
	app.Post("/api/v1/proxy/routes", p.APIAuthMiddleware, p.CaddyRouteSave)

	// 1. Test APIBackupHistoryLog
	reqLog := httptest.NewRequest("GET", "/api/v1/backups/history/"+strconv.FormatInt(histID, 10)+"/log", nil)
	reqLog.Header.Set("Authorization", "Bearer "+rawToken)
	respLog, err := app.Test(reqLog)
	if err != nil {
		t.Fatalf("app.Test failed: %v", err)
	}
	if respLog.StatusCode != http.StatusOK {
		t.Errorf("APIBackupHistoryLog returned %d, want 200", respLog.StatusCode)
	}
	var logData struct {
		Log    string `json:"log"`
		Status string `json:"status"`
	}
	_ = json.NewDecoder(respLog.Body).Decode(&logData)
	if logData.Log != "Test backup finished successfully" {
		t.Errorf("unexpected log content: %q", logData.Log)
	}

	// 2. Test APIBackupScheduleDelete
	reqDel := httptest.NewRequest("DELETE", "/api/v1/backups/schedules/"+strconv.FormatInt(schedID, 10), nil)
	reqDel.Header.Set("Authorization", "Bearer "+rawToken)
	respDel, err := app.Test(reqDel)
	if err != nil {
		t.Fatalf("app.Test failed: %v", err)
	}
	if respDel.StatusCode != http.StatusOK {
		t.Errorf("APIBackupScheduleDelete returned %d, want 200", respDel.StatusCode)
	}

	// Verify schedule is deleted
	if _, err := store.GetBackupSchedule(ctx, schedID); err == nil {
		t.Errorf("schedule was not deleted from database")
	}

	// 3. Test CaddyRouteSave with upstream and route_type aliases
	proxyPayload := map[string]interface{}{
		"domain":     "test.example.com",
		"upstream":   "http://127.0.0.1:9090",
		"route_type": "proxy",
		"enabled":    true,
	}
	payloadBytes, _ := json.Marshal(proxyPayload)
	reqProxy := httptest.NewRequest("POST", "/api/v1/proxy/routes", bytes.NewReader(payloadBytes))
	reqProxy.Header.Set("Authorization", "Bearer "+rawToken)
	reqProxy.Header.Set("Content-Type", "application/json")
	respProxy, err := app.Test(reqProxy)
	if err != nil {
		t.Fatalf("app.Test failed: %v", err)
	}
	if respProxy.StatusCode != http.StatusOK {
		t.Errorf("CaddyRouteSave returned %d, want 200", respProxy.StatusCode)
	}
	var proxyResp struct {
		OK    bool          `json:"ok"`
		Route db.ProxyRoute `json:"route"`
	}
	_ = json.NewDecoder(respProxy.Body).Decode(&proxyResp)
	if proxyResp.Route.Target != "http://127.0.0.1:9090" || proxyResp.Route.Kind != "proxy" {
		t.Errorf("expected Target=http://127.0.0.1:9090 and Kind=proxy, got Target=%q Kind=%q", proxyResp.Route.Target, proxyResp.Route.Kind)
	}
}

func TestCLIEndpoints_BackupResolutionAndAppLogsSafety(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := db.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer store.Close()

	p := &Panel{
		DB:             store,
		Store:          workspace.NewStore(tmpDir),
		WorkspacesRoot: tmpDir,
	}
	t.Cleanup(p.WaitBackground)

	ctx := context.Background()
	adminID, err := store.CreateUser(ctx, "cliadmin2", "hash", db.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser failed: %v", err)
	}
	rawToken, _, err := store.CreateAPIToken(ctx, adminID, "CLI Token", "cli", nil, true, true, true, true)
	if err != nil {
		t.Fatalf("CreateAPIToken failed: %v", err)
	}
	appID := "auto-upload"
	if err := store.CreateApp(ctx, appID, "Auto Upload", adminID); err != nil {
		t.Fatalf("CreateApp failed: %v", err)
	}
	destID, err := store.CreateBackupDestination(ctx, &adminID, "R2 Dest", "r2", `{"account_id":"acc","access_key_id":"key","secret_access_key":"sec","bucket":"bkt"}`)
	if err != nil {
		t.Fatalf("CreateBackupDestination failed: %v", err)
	}

	app := fiber.New()
	app.Post("/api/v1/backups/manual", p.APIAuthMiddleware, p.APIBackupManual)
	app.Post("/api/v1/backups/restore/:id", p.APIAuthMiddleware, p.APIBackupRestore)
	app.Get("/api/v1/backups/schedules", p.APIAuthMiddleware, p.APIBackupSchedulesList)
	app.Post("/api/v1/backups/schedules", p.APIAuthMiddleware, p.APIBackupScheduleCreate)
	app.Get("/api/v1/apps/:id/logs", p.APIAuthMiddleware, p.APIAppLogs)

	// 1. POST /api/v1/backups/schedules should resolve app_id from JSON body (not 404 from empty route param)
	schedBody, _ := json.Marshal(map[string]any{
		"app_id":          appID,
		"dest_id":         destID,
		"cron_expression": "0 2 * * *",
		"retention_count": 10,
		"backup_type":     "app",
	})
	reqSched := httptest.NewRequest("POST", "/api/v1/backups/schedules", bytes.NewReader(schedBody))
	reqSched.Header.Set("Authorization", "Bearer "+rawToken)
	reqSched.Header.Set("Content-Type", "application/json")
	respSched, err := app.Test(reqSched)
	if err != nil {
		t.Fatalf("schedule create request failed: %v", err)
	}
	if respSched.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/backups/schedules status = %d, want 200", respSched.StatusCode)
	}

	// 2. GET /api/v1/backups/schedules must emit snake_case fields expected by nd CLI
	reqList := httptest.NewRequest("GET", "/api/v1/backups/schedules", nil)
	reqList.Header.Set("Authorization", "Bearer "+rawToken)
	respList, err := app.Test(reqList)
	if err != nil {
		t.Fatalf("schedule list request failed: %v", err)
	}
	if respList.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/backups/schedules status = %d, want 200", respList.StatusCode)
	}
	var listRows []map[string]any
	if err := json.NewDecoder(respList.Body).Decode(&listRows); err != nil {
		t.Fatalf("decode schedule list: %v", err)
	}
	if len(listRows) != 1 {
		t.Fatalf("expected 1 schedule, got %d", len(listRows))
	}
	row := listRows[0]
	if row["app_id"] != appID || row["destination_id"] != float64(destID) || row["cron_expression"] != "0 2 * * *" || row["retention_count"] != float64(10) || row["keep_count"] != float64(10) || row["enabled"] != true {
		t.Fatalf("unexpected snake_case schedule DTO: %#v", row)
	}

	// 3. POST /api/v1/backups/manual with running backup row verifies app_id+dest_id resolved (returns 409 running, never 404 app not found)
	runningHistID, err := store.CreateBackupHistory(ctx, appID, destID, "app", "", "running", "", 0)
	if err != nil {
		t.Fatalf("CreateBackupHistory running failed: %v", err)
	}
	manualBody, _ := json.Marshal(map[string]any{
		"app_id":      appID,
		"dest_id":     destID,
		"backup_type": "app",
	})
	reqManual := httptest.NewRequest("POST", "/api/v1/backups/manual", bytes.NewReader(manualBody))
	reqManual.Header.Set("Authorization", "Bearer "+rawToken)
	reqManual.Header.Set("Content-Type", "application/json")
	respManual, err := app.Test(reqManual)
	if err != nil {
		t.Fatalf("manual backup request failed: %v", err)
	}
	if respManual.StatusCode != http.StatusConflict {
		t.Fatalf("POST /api/v1/backups/manual status = %d, want 409 (proving app+dest resolved past 404)", respManual.StatusCode)
	}

	// 4. POST /api/v1/backups/restore/:id must resolve hist.AppID (runningHistID returns 400 "backup not completed", NOT 404 "app not found")
	reqRestore := httptest.NewRequest("POST", "/api/v1/backups/restore/"+strconv.FormatInt(runningHistID, 10), nil)
	reqRestore.Header.Set("Authorization", "Bearer "+rawToken)
	respRestore, err := app.Test(reqRestore)
	if err != nil {
		t.Fatalf("restore request failed: %v", err)
	}
	if respRestore.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/backups/restore/:id status = %d, want 400 (proving hist.AppID resolved)", respRestore.StatusCode)
	}

	// 5. GET /api/v1/apps/:id/logs?service=foreign-container must return 404 instead of leaking foreign container logs
	reqForeignLogs := httptest.NewRequest("GET", "/api/v1/apps/"+appID+"/logs?service=unrelated-other-app-db", nil)
	reqForeignLogs.Header.Set("Authorization", "Bearer "+rawToken)
	respForeignLogs, err := app.Test(reqForeignLogs, 10000)
	if err != nil {
		t.Fatalf("logs request failed: %v", err)
	}
	if respForeignLogs.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /api/v1/apps/:id/logs for foreign container returned %d, want 404", respForeignLogs.StatusCode)
	}
}
