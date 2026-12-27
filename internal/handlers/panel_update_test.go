package handlers

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"panel/internal/db"
)

func TestRewriteComposePanelImage(t *testing.T) {
	raw := "services:\r\n" +
		"  caddy:\r\n" +
		"    image: caddy:2-alpine\r\n" +
		"  panel:\r\n" +
		"    image: masudranaxpert/nextdeploy:latest # keep comment\r\n" +
		"    restart: unless-stopped\r\n"
	got, oldRef, err := RewriteComposePanelImage(raw, "masudranaxpert/nextdeploy:v2.9.15")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if oldRef != "masudranaxpert/nextdeploy:latest" {
		t.Fatalf("unexpected oldRef %q", oldRef)
	}
	if !strings.Contains(got, "image: masudranaxpert/nextdeploy:v2.9.15 # keep comment\r\n") {
		t.Fatalf("did not preserve comment or CRLF:\n%q", got)
	}
	if !strings.Contains(got, "image: caddy:2-alpine\r\n") {
		t.Fatalf("modified unrelated service:\n%q", got)
	}

	// Refuse interpolated image refs.
	if _, _, err := RewriteComposePanelImage("services:\n  panel:\n    image: ${PANEL_IMAGE}\n", "repo:v2.9.15"); err == nil {
		t.Fatal("expected error for interpolated image ref")
	}
	// Refuse missing services.panel.image.
	if _, _, err := RewriteComposePanelImage("services:\n  web:\n    image: nginx\n", "repo:v2.9.15"); err == nil {
		t.Fatal("expected error when services.panel.image is missing")
	}
}

func TestValidatePanelUpdateTargetAndRepo(t *testing.T) {
	for _, ok := range []string{"latest", "v2.9.15", "v2.10.0", "v3.0.0"} {
		if err := validatePanelUpdateTarget(ok); err != nil {
			t.Errorf("expected %q valid, got %v", ok, err)
		}
	}
	for _, bad := range []string{"", "v2.9.14", "v2.8.0", "v1.99.99", "main", "2.9.15", "v2.9.15;id"} {
		if err := validatePanelUpdateTarget(bad); err == nil {
			t.Errorf("expected %q rejected", bad)
		}
	}
	if repo, err := imageRepoFromRef("docker.io/masudranaxpert/nextdeploy:v2.9.15"); err != nil || repo != "docker.io/masudranaxpert/nextdeploy" {
		t.Fatalf("unexpected repo=%q err=%v", repo, err)
	}
	if repo, err := imageRepoFromRef("masudranaxpert/nextdeploy@sha256:abcdef"); err != nil || repo != "masudranaxpert/nextdeploy" {
		t.Fatalf("unexpected digest repo=%q err=%v", repo, err)
	}
	if _, err := imageRepoFromRef("${PANEL_IMAGE}"); err == nil {
		t.Fatal("expected interpolated ref rejected")
	}
}

func TestBackupSQLiteOnlinePreservesRows(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "panel.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	if err := database.SetSetting(context.Background(), "panel_test_key", "panel_test_val"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	p := &Panel{DB: database}
	bakPath := filepath.Join(dir, "backups", "panel.bak.db")
	if err := p.backupSQLiteOnline(context.Background(), bakPath); err != nil {
		t.Fatalf("backupSQLiteOnline: %v", err)
	}

	bakDB, err := db.Open(bakPath)
	if err != nil {
		t.Fatalf("open backup db: %v", err)
	}
	defer bakDB.Close()
	if got := bakDB.GetSetting(context.Background(), "panel_test_key"); got != "panel_test_val" {
		t.Fatalf("backup missing row: got %q", got)
	}
}

func TestCachedOriginCASingleFlight(t *testing.T) {
	var p Panel
	t0 := time.Date(2026, 12, 27, 5, 0, 0, 0, time.UTC)
	var calls int32
	fetch := func(context.Context) (string, string, string) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(40 * time.Millisecond)
		return "PEM-SF\n", "sha-sf", "ok"
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, sha, st := p.cachedOriginCA(context.Background(), t0, fetch)
			if st != "ok" || sha != "sha-sf" {
				t.Errorf("unexpected result: st=%s sha=%s", st, sha)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("L4: expected single-flight fetch count 1, got %d", got)
	}
}
