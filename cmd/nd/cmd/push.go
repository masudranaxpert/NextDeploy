package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nd/internal/client"
	"nd/internal/config"
	"nd/internal/sync"
	"nd/internal/ui"
)

// PushResult represents the structured JSON output for nd push --json.
type PushResult struct {
	AppID       string   `json:"app_id"`
	Uploaded    int      `json:"uploaded"`
	Deleted     int      `json:"deleted"`
	InSync      int      `json:"in_sync"`
	FilesPruned []string `json:"files_pruned,omitempty"`
	DeployJobID string   `json:"deploy_job_id,omitempty"`
	Status      string   `json:"status"`
}

// RunPush syncs local workspace files to the server and optionally triggers deploy.
// Usage: nd push [app_id] [local_dir] [--deploy] [--rebuild] [--prune] [-y] [--json]
func RunPush(cl *client.Client, rawArgs []string) error {
	prune := false
	autoConfirm := false
	jsonOutput := false
	doDeploy := false
	rebuild := false
	noWait := false
	waitTimeout := 15 * time.Minute
	var args []string
	var flagAppID string

	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		switch {
		case a == "-h" || a == "--help":
			fmt.Println("Usage: nd push [app_id] [local_path] [--deploy] [--rebuild] [--timeout <dur>] [--no-wait] [--prune] [-y] [--json]")
			fmt.Println("\nPush local workspace files or a single file to the server.")
			fmt.Println("\nFlags:")
			fmt.Println("  -a, --app <app_id>         Target application ID (optional if linked)")
			fmt.Println("  -d, --deploy               Trigger auto-deployment after push")
			fmt.Println("  --rebuild                  Pull base images and rebuild (implies --deploy)")
			fmt.Println("  --timeout, --wait <dur>    Max wait time for deploy completion (default: 15m)")
			fmt.Println("  --no-wait                  Return as soon as deployment starts")
			fmt.Println("  --prune                    Delete server-only files not found locally")
			fmt.Println("  -y, --yes                  Auto-confirm prune without prompt")
			fmt.Println("  -j, --json                 Output result as JSON")
			return nil
		case a == "--deploy" || a == "-d":
			doDeploy = true
		case a == "--rebuild":
			rebuild = true
			doDeploy = true
		case a == "--no-wait":
			noWait = true
			waitTimeout = 0
		case (a == "--timeout" || a == "--wait") && i+1 < len(rawArgs):
			i++
			d, perr := parseTimeoutArg(rawArgs[i])
			if perr != nil {
				return perr
			}
			waitTimeout = d
			noWait = d == 0
		case strings.HasPrefix(a, "--timeout="):
			d, perr := parseTimeoutArg(strings.TrimPrefix(a, "--timeout="))
			if perr != nil {
				return perr
			}
			waitTimeout = d
			noWait = d == 0
		case strings.HasPrefix(a, "--wait="):
			d, perr := parseTimeoutArg(strings.TrimPrefix(a, "--wait="))
			if perr != nil {
				return perr
			}
			waitTimeout = d
			noWait = d == 0
		case a == "--prune":
			prune = true
		case a == "-y" || a == "--yes":
			autoConfirm = true
		case a == "--json" || a == "-j":
			jsonOutput = true
		case (a == "-a" || a == "--app") && i+1 < len(rawArgs):
			flagAppID = rawArgs[i+1]
			i++
		case strings.HasPrefix(a, "--app="):
			flagAppID = strings.TrimPrefix(a, "--app=")
		case strings.HasPrefix(a, "-a="):
			flagAppID = strings.TrimPrefix(a, "-a=")
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("unknown flag %q (run 'nd push --help' for usage)", a)
		default:
			args = append(args, a)
		}
	}

	var appID string
	target := "."

	if flagAppID != "" {
		appID = flagAppID
		if len(args) >= 1 {
			target = args[0]
		}
	} else if len(args) == 0 {
		pc, err := config.LoadProject(".")
		if err != nil || pc.AppID == "" {
			return fmt.Errorf("app_id required: nd push [app_id] [local_path] (or run 'nd link <app_id>' first)")
		}
		appID = pc.AppID
		target = "."
	} else if len(args) == 1 {
		pc, lerr := config.LoadProject(".")
		if lerr == nil && pc.AppID != "" {
			// If target exists locally on disk (file or directory), use it as target for linked app
			if _, serr := os.Stat(args[0]); serr == nil {
				appID = pc.AppID
				target = args[0]
			} else {
				appID = args[0]
				target = "."
			}
		} else {
			appID = args[0]
			target = "."
		}
	} else {
		appID = args[0]
		target = args[1]
	}

	abs, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("invalid path: %w", err)
	}
	targetFi, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("file or directory not found: %s", target)
	}

	if err := guardGitSourceForPush(cl, appID); err != nil {
		return err
	}

	// Single file push mode
	if !targetFi.IsDir() {
		cwd, _ := os.Getwd()
		rel, rerr := filepath.Rel(cwd, abs)
		if rerr != nil || strings.HasPrefix(rel, "..") {
			cwd = filepath.Dir(abs)
			rel = filepath.Base(abs)
		}
		relSlash := filepath.ToSlash(rel)

		if !jsonOutput {
			fmt.Printf("→ Pushing single file: %s (%d bytes) to %s\n", relSlash, targetFi.Size(), appID)
		}

		tarReader, _, err := sync.PackTarGz(cwd, []string{relSlash})
		if err != nil {
			return fmt.Errorf("pack failed: %w (deployment aborted)", err)
		}

		tarBytes, err := io.ReadAll(tarReader)
		if err != nil {
			return fmt.Errorf("read tar failed: %w (deployment aborted)", err)
		}

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, err := mw.CreateFormFile("archive", "workspace.tar.gz")
		if err != nil {
			return fmt.Errorf("archive part creation failed: %w (deployment aborted)", err)
		}
		if _, err := part.Write(tarBytes); err != nil {
			return fmt.Errorf("archive write failed: %w (deployment aborted)", err)
		}
		_ = mw.Close()

		respBody, status, err := cl.DoRaw("POST",
			"/api/v1/apps/"+url.PathEscape(appID)+"/workspace/archive",
			mw.FormDataContentType(),
			&buf)
		if err != nil {
			return fmt.Errorf("upload failed: %w (deployment aborted)", err)
		}
		if status >= 400 {
			return fmt.Errorf("upload error: %s (deployment aborted)", client.JSONError(respBody))
		}

		if !jsonOutput {
			ui.Success("Successfully pushed %s to %s", relSlash, appID)
		}

		jobID := ""
		if doDeploy {
			jobID, err = triggerPushDeploy(cl, appID, rebuild, jsonOutput, waitTimeout)
			if err != nil {
				return err
			}
		}
		if jsonOutput {
			res := PushResult{
				AppID:       appID,
				Uploaded:    1,
				DeployJobID: jobID,
				Status:      "success",
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		}
		if doDeploy {
			if noWait && jobID != "" {
				fmt.Printf("✓ Push completed; deployment started (Job ID: %s). Follow it with: nd logs %s --deploy -f\n", jobID, appID)
			} else {
				fmt.Println("✓ Push and deployment completed successfully.")
			}
		}
		return nil
	}

	if !jsonOutput {
		fmt.Printf("→ Scanning local files in %s\n", abs)
	}
	localHashes, err := sync.LocalHashes(abs)
	if err != nil {
		return fmt.Errorf("local scan failed: %w", err)
	}
	if !jsonOutput {
		fmt.Printf("  Found %d files locally\n", len(localHashes))
		fmt.Println("→ Fetching server manifest...")
	}

	// Fetch server manifest with locks included so lockfiles are checked via hash and not needlessly re-uploaded
	manifestBody, status, err := cl.Do("GET", "/api/v1/apps/"+url.PathEscape(appID)+"/manifest?hash=true&include_locks=true", nil)
	if err != nil {
		return fmt.Errorf("manifest fetch failed: %w (deployment aborted)", err)
	}
	if status >= 400 {
		return fmt.Errorf("manifest error: %s (deployment aborted)", client.JSONError(manifestBody))
	}

	// Compute diff
	toUpload, toDelete, err := sync.Diff(manifestBody, localHashes)
	if err != nil {
		return fmt.Errorf("diff computation failed: %w (deployment aborted)", err)
	}

	// Exclude protected environment and configuration files from pruning defensively
	var safeToDelete []string
	for _, p := range toDelete {
		clean := filepath.ToSlash(strings.TrimSpace(p))
		base := filepath.Base(clean)
		if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasPrefix(clean, ".nd/") || clean == ".nd" {
			continue
		}
		safeToDelete = append(safeToDelete, p)
	}
	toDelete = safeToDelete

	inSyncCount := len(localHashes) - len(toUpload)
	if !jsonOutput {
		fmt.Printf("  %d to upload, %d server-only, %d in sync\n",
			len(toUpload), len(toDelete), inSyncCount)
	}

	if len(toUpload) == 0 && (!prune || len(toDelete) == 0) && !doDeploy {
		if jsonOutput {
			res := PushResult{
				AppID:    appID,
				Uploaded: 0,
				Deleted:  0,
				InSync:   inSyncCount,
				Status:   "already_in_sync",
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(res)
		}
		fmt.Println("✓ Already in sync — nothing to push.")
		return nil
	}
	if len(toUpload) == 0 && (!prune || len(toDelete) == 0) && !jsonOutput {
		fmt.Println("✓ Files already in sync — proceeding to deploy...")
	}

	// Step 1: Upload changed files as multipart tar.gz
	if len(toUpload) > 0 {
		if !jsonOutput {
			fmt.Printf("→ Uploading %d changed file(s)...\n", len(toUpload))
		}

		tarReader, _, err := sync.PackTarGz(abs, toUpload)
		if err != nil {
			return fmt.Errorf("pack failed: %w (deployment aborted)", err)
		}

		tarBytes, err := io.ReadAll(tarReader)
		if err != nil {
			return fmt.Errorf("read tar failed: %w (deployment aborted)", err)
		}

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		part, err := mw.CreateFormFile("archive", "workspace.tar.gz")
		if err != nil {
			return fmt.Errorf("archive part creation failed: %w (deployment aborted)", err)
		}
		if _, err := part.Write(tarBytes); err != nil {
			return fmt.Errorf("archive write failed: %w (deployment aborted)", err)
		}
		_ = mw.Close()

		respBody, status, err := cl.DoRaw("POST",
			"/api/v1/apps/"+url.PathEscape(appID)+"/workspace/archive",
			mw.FormDataContentType(),
			&buf)
		if err != nil {
			return fmt.Errorf("upload failed: %w (deployment aborted)", err)
		}
		if status >= 400 {
			return fmt.Errorf("upload error: %s (deployment aborted)", client.JSONError(respBody))
		}

		var resp struct {
			FilesExtracted int `json:"files_extracted"`
		}
		_ = json.Unmarshal(respBody, &resp)
		if resp.FilesExtracted == 0 && len(toUpload) > 0 {
			return fmt.Errorf("upload error: no files were extracted on server (deployment aborted)")
		}
		if !jsonOutput {
			fmt.Printf("  ✓ %d file(s) extracted on server\n", resp.FilesExtracted)
		}
	}

	// Step 2: Handle deletions (opt-in with --prune, batched via workspace_apply)
	deletedCount := 0
	var deletedFiles []string
	if len(toDelete) > 0 {
		if !prune {
			if !jsonOutput {
				fmt.Printf("  • Notice: %d server-only file(s) not pruned (run with --prune to sync deletions).\n", len(toDelete))
			}
		} else {
			if !autoConfirm && !jsonOutput {
				fmt.Printf("\nWARNING: --prune will permanently delete the following %d file(s) on the server:\n", len(toDelete))
				for _, p := range toDelete {
					fmt.Printf("  - %s\n", p)
				}
				fmt.Print("Proceed with pruning? (y/N): ")
				var confirm string
				_, _ = fmt.Scanln(&confirm)
				confirm = strings.ToLower(strings.TrimSpace(confirm))
				if confirm != "y" && confirm != "yes" {
					if !jsonOutput {
						fmt.Println("Pruning cancelled.")
					}
					toDelete = nil
				}
			}

			if len(toDelete) > 0 {
				if !jsonOutput {
					fmt.Printf("→ Pruning %d remote file(s)...\n", len(toDelete))
				}
				delBody, delStatus, delErr := cl.Do("POST", "/api/v1/apps/"+url.PathEscape(appID)+"/workspace/apply", map[string]interface{}{
					"deletes": toDelete,
				})
				if delErr != nil {
					return fmt.Errorf("prune failed: %w (deployment aborted)", delErr)
				}
				if delStatus >= 400 {
					return fmt.Errorf("prune error: %s (deployment aborted)", client.JSONError(delBody))
				}
				deletedCount = len(toDelete)
				deletedFiles = toDelete
				if !jsonOutput {
					fmt.Printf("  ✓ %d remote file(s) pruned\n", deletedCount)
				}
			}
		}
	}

	jobID := ""
	if doDeploy {
		jobID, err = triggerPushDeploy(cl, appID, rebuild, jsonOutput, waitTimeout)
		if err != nil {
			return err
		}
	}

	if jsonOutput {
		res := PushResult{
			AppID:       appID,
			Uploaded:    len(toUpload),
			Deleted:     deletedCount,
			InSync:      inSyncCount,
			FilesPruned: deletedFiles,
			DeployJobID: jobID,
			Status:      "success",
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	if doDeploy {
		if noWait && jobID != "" {
			fmt.Printf("✓ Push completed; deployment started (Job ID: %s). Follow it with: nd logs %s --deploy -f\n", jobID, appID)
		} else {
			fmt.Println("✓ Push and deployment completed successfully.")
		}
	} else {
		fmt.Println("✓ Workspace synchronized successfully. (Run with --deploy to auto-deploy)")
	}
	return nil
}

func triggerPushDeploy(cl *client.Client, appID string, rebuild, jsonOutput bool, waitTimeout time.Duration) (string, error) {
	if !jsonOutput {
		if rebuild {
			fmt.Println("→ Rebuilding & deploying...")
		} else {
			fmt.Println("→ Deploying...")
		}
	}
	initWaitSec := 0
	httpTimeout := 30 * time.Second
	if waitTimeout > 0 {
		initWaitSec = int(waitTimeout.Seconds())
		if initWaitSec < 1 {
			initWaitSec = 1
		}
		if initWaitSec > 60 {
			initWaitSec = 60
		}
		httpTimeout = time.Duration(initWaitSec)*time.Second + 30*time.Second
		if httpTimeout < 90*time.Second {
			httpTimeout = 90 * time.Second
		}
	}
	payload := map[string]interface{}{
		"wait_seconds": initWaitSec,
	}
	if rebuild {
		payload["rebuild"] = true
	}
	body, status, err := cl.DoWithTimeout("POST", "/api/v1/apps/"+url.PathEscape(appID)+"/deploy", payload, httpTimeout)
	if err != nil {
		return "", fmt.Errorf("deploy failed: %w", err)
	}
	if status >= 400 {
		return "", fmt.Errorf("deploy error: %s", client.JSONError(body))
	}

	var depData struct {
		JobID      string  `json:"job_id"`
		Status     string  `json:"status"`
		OK         *bool   `json:"ok"`
		DurationS  float64 `json:"duration_s"`
		Message    string  `json:"message"`
		OutputTail string  `json:"output_tail"`
		Error      string  `json:"error"`
	}
	if err := json.Unmarshal(body, &depData); err != nil {
		return "", fmt.Errorf("deploy error: unexpected response from server (%w)", err)
	}
	if depData.Error != "" {
		return "", fmt.Errorf("deploy error: %s", depData.Error)
	}
	if waitTimeout <= 0 && depData.Status == "started" {
		return depData.JobID, nil
	}
	if (depData.Status == "timeout" || (depData.Status == "started" && depData.JobID != "")) && waitTimeout > 0 {
		if !jsonOutput && depData.Status == "timeout" {
			fmt.Printf("→ Build still running, waiting up to %s for Job %s...\n", waitTimeout.Round(time.Second), depData.JobID)
		}
		pollRes, pollErr := waitForDeployCompletion(cl, appID, depData.JobID, depData.DurationS, waitTimeout, !jsonOutput)
		if pollRes.Completed {
			if pollRes.OK {
				return depData.JobID, nil
			}
			tail := pollRes.Tail
			if tail == "" {
				tail = depData.OutputTail
			}
			if !jsonOutput && tail != "" {
				fmt.Println(tail)
			}
			return "", fmt.Errorf("deploy failed after %.0fs (job_id=%s)", pollRes.DurationS, depData.JobID)
		}
		if !jsonOutput && depData.OutputTail != "" {
			fmt.Println(depData.OutputTail)
		}
		if pollErr != nil {
			return "", fmt.Errorf("deployment status check failed (job_id=%s): %w", depData.JobID, pollErr)
		}
		return "", fmt.Errorf("deployment did not finish within wait window (status=timeout, job_id=%s); check progress with: nd logs --deploy -f", depData.JobID)
	}
	if depData.Status == "timeout" {
		if !jsonOutput && depData.OutputTail != "" {
			fmt.Println(depData.OutputTail)
		}
		return "", fmt.Errorf("deployment did not finish within wait window (status=timeout, job_id=%s); check progress with: nd logs --deploy -f", depData.JobID)
	}
	if (depData.OK != nil && !*depData.OK) || (depData.OK == nil && depData.Status != "success" && depData.Status != "started") {
		if !jsonOutput && depData.OutputTail != "" {
			fmt.Println(depData.OutputTail)
		}
		msg := depData.Message
		if msg == "" {
			msg = fmt.Sprintf("status=%q", depData.Status)
		}
		return "", fmt.Errorf("deploy failed (%s, job_id=%s)", msg, depData.JobID)
	}
	return depData.JobID, nil
}
