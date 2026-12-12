package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"panel/internal/db"
	"panel/internal/dockerx"
	"panel/internal/workspace"

	"github.com/gofiber/fiber/v2"
)

func TestDeploySafety_BusyLocksAndConcurrentLogging(t *testing.T) {
	tmpDir := t.TempDir()
	store, err := db.Open(filepath.Join(tmpDir, "safety.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	p := &Panel{
		DB:             store,
		Store:          workspace.NewStore(tmpDir),
		WorkspacesRoot: tmpDir,
	}
	t.Cleanup(p.WaitBackground)

	ctx := context.Background()
	adminID, err := store.CreateUser(ctx, "safetyadmin", "hash", db.RoleAdmin)
	if err != nil {
		t.Fatalf("CreateUser failed: %v", err)
	}
	rawTok, _, err := store.CreateAPIToken(ctx, adminID, "Safety Tok", "cli", nil, true, true, true, true)
	if err != nil {
		t.Fatalf("CreateAPIToken failed: %v", err)
	}
	appID := "stateful-app"
	if err := store.CreateApp(ctx, appID, "Stateful App", adminID); err != nil {
		t.Fatalf("CreateApp failed: %v", err)
	}
	if err := store.InsertDeployLogWithSnapshot(ctx, appID, "Deploy", true, "ok", "blue", "abc123", "", ""); err != nil {
		t.Fatalf("InsertDeployLogWithSnapshot failed: %v", err)
	}
	hist, err := store.ListDeployLogs(ctx, appID, 1)
	if err != nil || len(hist) == 0 {
		t.Fatalf("ListDeployLogs failed: %v", err)
	}
	depIDStr := fmt.Sprintf("%d", hist[0].ID)

	// Ensure workspace compose exists so APIAppDeploy reaches StartComposeJob.
	appDir := p.Store.Path(appID)
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatalf("MkdirAll workspace failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "docker-compose.yml"), []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o644); err != nil {
		t.Fatalf("WriteFile compose failed: %v", err)
	}

	// Simulate an in-flight deploy job and verify concurrent StartComposeJob + APIs reject cleanly with busy/409.
	r := p.GetDeployRun(appID)
	r.Mu.Lock()
	r.Running = true
	r.JobID = "job_active_1"
	r.Action = "Deploy"
	r.Mu.Unlock()

	if _, serr := p.StartComposeJob(appID, "nextdeploy-"+appID, nil, "Deploy", func(context.Context, string, []string, string, io.Writer, []string) dockerx.Result {
		return dockerx.Result{OK: true}
	}, ""); serr == nil || !strings.HasPrefix(serr.Error(), "busy:") {
		t.Fatalf("expected busy error from StartComposeJob while active, got: %v", serr)
	}

	app := fiber.New()
	app.Post("/api/v1/apps/:id/deploy", p.APIAuthMiddleware, p.APIAppDeploy)
	app.Post("/apps/:id/slots/promote", p.PromoteSlot)
	app.Post("/apps/:id/rollback/:depId", p.RollbackDeployment)

	// 1. APIAppDeploy returns 409 status=busy
	reqDep := httptest.NewRequest("POST", "/api/v1/apps/"+appID+"/deploy", bytes.NewReader([]byte(`{"wait_seconds":0}`)))
	reqDep.Header.Set("Authorization", "Bearer "+rawTok)
	reqDep.Header.Set("Content-Type", "application/json")
	respDep, err := app.Test(reqDep, 10000)
	if err != nil {
		t.Fatalf("APIAppDeploy request failed: %v", err)
	}
	if respDep.StatusCode != http.StatusConflict {
		t.Fatalf("APIAppDeploy busy status = %d, want 409", respDep.StatusCode)
	}
	var depResp map[string]any
	_ = json.NewDecoder(respDep.Body).Decode(&depResp)
	if depResp["status"] != "busy" {
		t.Fatalf("expected status=busy body, got %#v", depResp)
	}

	// 2. PromoteSlot returns 409 status=busy (when slot image check would normally follow or right on reserve)
	reqProm := httptest.NewRequest("POST", "/apps/"+appID+"/slots/promote", nil)
	respProm, err := app.Test(reqProm, 10000)
	if err != nil {
		t.Fatalf("PromoteSlot request failed: %v", err)
	}
	// If SlotImageExists is false on a host without docker images for green, promote returns 400 before lock;
	// verify tryReserveAppLifecycle directly AND test RollbackDeployment (commit/same-slot path) too.
	if respProm.StatusCode != http.StatusConflict && respProm.StatusCode != http.StatusBadRequest {
		t.Fatalf("PromoteSlot unexpected status = %d", respProm.StatusCode)
	}

	// 3. RollbackDeployment returns 409 status=busy while lifecycle is active
	reqRb := httptest.NewRequest("POST", "/apps/"+appID+"/rollback/"+depIDStr, nil)
	respRb, err := app.Test(reqRb, 10000)
	if err != nil {
		t.Fatalf("RollbackDeployment request failed: %v", err)
	}
	if respRb.StatusCode != http.StatusConflict {
		t.Fatalf("RollbackDeployment busy status = %d, want 409", respRb.StatusCode)
	}

	// Clear active run and test tryReserveAppLifecycle mutual exclusion
	r.Mu.Lock()
	r.Running = false
	r.Mu.Unlock()

	release, lerr := p.tryReserveAppLifecycle(appID, "Promote Slot")
	if lerr != nil {
		t.Fatalf("tryReserveAppLifecycle failed when idle: %v", lerr)
	}
	if _, lerr2 := p.tryReserveAppLifecycle(appID, "Rollback"); lerr2 == nil || !strings.HasPrefix(lerr2.Error(), "busy:") {
		t.Fatalf("expected second tryReserveAppLifecycle to return busy error, got: %v", lerr2)
	}
	release()
	// Calling release twice is safe and idempotent.
	release()

	// 4. Concurrent logLine + DeploySnapshot safety (race-free)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				r.logLine(fmt.Sprintf("worker-%d line-%d", worker, j))
				_, _, _ = p.DeploySnapshot(appID)
			}
		}(i)
	}
	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for concurrent logLine/DeploySnapshot test")
	}
}
