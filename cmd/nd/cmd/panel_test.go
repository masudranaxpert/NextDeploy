package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nd/internal/client"
	"nd/internal/config"
)

func newTestPanelClient(serverURL string) *client.Client {
	return client.New(config.Config{
		ServerURL: serverURL,
		Token:     "tok_test_admin",
	}, "sess-test", "2.9.15")
}

func TestPanelUpdateLegacy404ShowsSSHHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me", "/api/v1/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{"role": "admin", "username": "admin"})
		case "/api/v1/system/version":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	ops := &panelOps{
		stdout: &stdout,
		stderr: &stderr,
		stdin:  strings.NewReader(""),
		fetch:  func() (string, error) { return "v2.9.15", nil },
		sleep:  func(time.Duration) {},
		now:    time.Now,
	}
	err := runPanelWithOps(newTestPanelClient(srv.URL), []string{"update", "--yes"}, ops)
	if err == nil {
		t.Fatal("expected error for legacy 404 panel")
	}
	if !strings.Contains(stderr.String(), "sudo nextdeploy-update") {
		t.Fatalf("expected SSH hint on stderr, got %q", stderr.String())
	}
}

func TestPanelUpdatePollsThroughRestartToSuccess(t *testing.T) {
	var polls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me", "/api/v1/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{"role": "admin", "username": "admin"})
		case "/api/v1/system/version":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version": "v2.9.15",
				"mode":    "docker-compose",
			})
		case "/api/v1/system/update":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["version"] != "v2.9.16" {
				t.Errorf("unexpected target version %v", body["version"])
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":         "starting",
				"from_version":   "v2.9.15",
				"target_version": "v2.9.16",
			})
		case "/api/v1/system/update/status":
			n := atomic.AddInt32(&polls, 1)
			if n == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"version":         "v2.9.16",
				"updater_running": false,
				"state": map[string]any{
					"status":       "succeeded",
					"from_version": "v2.9.15",
					"to_version":   "v2.9.16",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	ops := &panelOps{
		stdout: &stdout,
		stderr: &stderr,
		stdin:  strings.NewReader(""),
		fetch:  func() (string, error) { return "v2.9.16", nil },
		sleep:  func(time.Duration) {},
		now:    time.Now,
	}
	if err := runPanelWithOps(newTestPanelClient(srv.URL), []string{"update", "--yes"}, ops); err != nil {
		t.Fatalf("expected successful update after 502 retry, got %v (stderr=%s)", err, stderr.String())
	}
	if atomic.LoadInt32(&polls) < 2 {
		t.Fatalf("expected >=2 status polls, got %d", polls)
	}
}

func TestPanelUpdateRejectsOldTarget(t *testing.T) {
	if err := validateTargetVersionCLI("v2.9.14"); err == nil {
		t.Fatal("expected v2.9.14 rejected as target")
	}
	if err := validateTargetVersionCLI("v2.9.15"); err != nil {
		t.Fatalf("expected v2.9.15 accepted, got %v", err)
	}
	if err := validateTargetVersionCLI("latest"); err != nil {
		t.Fatalf("expected latest accepted, got %v", err)
	}
}

func TestNextSwitchGenerationNumberScansExistingDirs(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "panels.gen-000005"), 0o750)
	_ = os.MkdirAll(filepath.Join(dir, "origins.gen-000007"), 0o750)
	if got := nextSwitchGenerationNumber(dir, 2); got != 8 {
		t.Fatalf("expected next gen 8, got %d", got)
	}
}
