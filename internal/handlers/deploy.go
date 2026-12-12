package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"panel/internal/caddy"
	"panel/internal/db"
	"panel/internal/dockerapi"
	"panel/internal/dockerx"
	"panel/internal/proxy"
)

const (
	deployLogTimeLayout     = "2006-Jan-02 15:04:05.000000"
	maxDeployRunOutputBytes = 2 * 1024 * 1024
)

type DeployRun struct {
	Mu         sync.Mutex
	JobID      string
	Running    bool
	Action     string
	Output     bytes.Buffer
	LineCarry  []byte
	OK         bool
	FinishedAt time.Time
}

// DeployJobRecord stores snapshot info for deploy jobs trackable by agents/polling.
type DeployJobRecord struct {
	JobID      string    `json:"job_id"`
	AppID      string    `json:"app_id"`
	Action     string    `json:"action"`
	Running    bool      `json:"running"`
	OK         bool      `json:"ok"`
	Output     string    `json:"output"`
	CreatedAt  time.Time `json:"created_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
}

// deployJobTTL is how long a finished job stays in memory for status polling. Every job keeps
// its full build output, and the log is already stored in the database (deploy logs), so old
// jobs only cost memory; without pruning the panel grew with every deploy until a restart.
const deployJobTTL = 2 * time.Hour

// pruneDeployJobsLocked drops finished jobs older than deployJobTTL, keeping each app's latest
// job (LatestDeployJobForApp). The caller holds deployMu.
func pruneDeployJobsLocked(jobs map[string]*DeployJobRecord, now time.Time) {
	latest := make(map[string]*DeployJobRecord, len(jobs))
	for _, j := range jobs {
		if cur, ok := latest[j.AppID]; !ok || j.CreatedAt.After(cur.CreatedAt) {
			latest[j.AppID] = j
		}
	}
	for id, j := range jobs {
		if j.Running || latest[j.AppID] == j {
			continue
		}
		finished := j.FinishedAt
		if finished.IsZero() {
			finished = j.CreatedAt
		}
		if now.Sub(finished) > deployJobTTL {
			delete(jobs, id)
		}
	}
}

func (p *Panel) RemoveDeployRun(appID string) {
	p.deployMu.Lock()
	defer p.deployMu.Unlock()
	delete(p.deployRuns, appID)
}

func (p *Panel) GetDeployRun(appID string) *DeployRun {
	p.deployMu.Lock()
	defer p.deployMu.Unlock()
	if p.deployRuns == nil {
		p.deployRuns = make(map[string]*DeployRun)
	}
	if r, ok := p.deployRuns[appID]; ok {
		return r
	}
	r := &DeployRun{}
	p.deployRuns[appID] = r
	return r
}

func (p *Panel) DeploySnapshot(appID string) (out, action string, running bool) {
	r := p.GetDeployRun(appID)
	r.Mu.Lock()
	defer r.Mu.Unlock()
	return r.Output.String(), r.Action, r.Running
}

// GetDeployJob returns the job status by job ID.
func (p *Panel) GetDeployJob(jobID string) (DeployJobRecord, bool) {
	p.deployMu.Lock()
	defer p.deployMu.Unlock()
	if p.deployJobs == nil {
		return DeployJobRecord{}, false
	}
	rec, ok := p.deployJobs[jobID]
	if !ok {
		return DeployJobRecord{}, false
	}
	out := *rec
	if out.Running {
		if r, has := p.deployRuns[out.AppID]; has && r.JobID == jobID {
			r.Mu.Lock()
			out.Output = r.Output.String()
			r.Mu.Unlock()
		}
	}
	return out, true
}

// LatestDeployJobForApp returns the most recent deploy job for an app.
func (p *Panel) LatestDeployJobForApp(appID string) (DeployJobRecord, bool) {
	p.deployMu.Lock()
	defer p.deployMu.Unlock()
	if p.deployJobs == nil {
		return DeployJobRecord{}, false
	}
	var latest *DeployJobRecord
	for _, job := range p.deployJobs {
		if job.AppID == appID {
			if latest == nil || job.CreatedAt.After(latest.CreatedAt) {
				latest = job
			}
		}
	}
	if latest == nil {
		return DeployJobRecord{}, false
	}
	out := *latest
	if out.Running {
		if r, has := p.deployRuns[appID]; has && r.JobID == out.JobID {
			r.Mu.Lock()
			out.Output = r.Output.String()
			r.Mu.Unlock()
		}
	}
	return out, true
}

type deployRunWriter struct {
	r *DeployRun
}

func (r *DeployRun) logLine(line string) {
	r.Mu.Lock()
	r.writeTimestampedLineLocked(line)
	r.Mu.Unlock()
}

func (p *Panel) tryReserveAppLifecycle(appID, action string) (func(), error) {
	r := p.GetDeployRun(appID)
	r.Mu.Lock()
	if r.Running {
		activeJobID := r.JobID
		activeAction := r.Action
		r.Mu.Unlock()
		return nil, fmt.Errorf("busy: %s (%s) is already in progress for app %q", activeAction, activeJobID, appID)
	}
	r.Running = true
	r.Action = action
	r.JobID = fmt.Sprintf("op_%s_%d", appID, time.Now().UnixNano()/1e6)
	r.FinishedAt = time.Time{}
	r.Mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.Mu.Lock()
			r.Running = false
			r.FinishedAt = time.Now()
			r.Mu.Unlock()
		})
	}, nil
}

func (p *Panel) waitForOtherSlotsStopped(ctx context.Context, app db.App, appID, targetSlot, slotProject string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	checkProjects := make(map[string]bool)
	for _, slot := range []string{"blue", "green"} {
		if slot == targetSlot {
			continue
		}
		if proj := strings.TrimSpace(p.SlotProjectName(app, appID, slot)); proj != "" && proj != slotProject {
			checkProjects[proj] = true
		}
	}
	for _, cand := range p.ComposeProjectCandidates(ctx, app, appID) {
		cand = strings.TrimSpace(cand)
		if cand != "" && cand != slotProject {
			checkProjects[cand] = true
		}
	}
	if len(checkProjects) == 0 {
		return nil
	}

	for {
		var stillRunning []string
		for proj := range checkProjects {
			rows, err := dockerapi.ComposePS(ctx, proj)
			if err != nil {
				continue
			}
			for _, row := range rows {
				if strings.EqualFold(row.State, "running") || strings.HasPrefix(strings.ToLower(row.Status), "up") {
					stillRunning = append(stillRunning, row.Name)
				}
			}
		}
		if len(stillRunning) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for previous slot containers to stop (%s)", strings.Join(stillRunning, ", "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (r *DeployRun) writeTimestampedLineLocked(line string) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return
	}
	if r.Output.Len() >= maxDeployRunOutputBytes {
		return
	}
	r.Output.WriteString(time.Now().Format(deployLogTimeLayout))
	r.Output.WriteString(" ")
	r.Output.WriteString(line)
	r.Output.WriteByte('\n')
}

func (r *DeployRun) writeTimestampedBlockLocked(s string) {
	for _, line := range strings.Split(s, "\n") {
		r.writeTimestampedLineLocked(line)
	}
}

func (r *DeployRun) flushLogLineCarryLocked() {
	if len(r.LineCarry) == 0 {
		return
	}
	r.writeTimestampedLineLocked(string(r.LineCarry))
	r.LineCarry = nil
}

func (w *deployRunWriter) Write(p []byte) (int, error) {
	w.r.Mu.Lock()
	defer w.r.Mu.Unlock()
	data := append(w.r.LineCarry, p...)
	w.r.LineCarry = nil
	written := len(p)
	for len(data) > 0 {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			w.r.LineCarry = append([]byte(nil), data...)
			return written, nil
		}
		line := data[:idx]
		data = data[idx+1:]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		w.r.writeTimestampedLineLocked(string(line))
	}
	return written, nil
}

func (p *Panel) StartComposeJob(id, project string, composePaths []string, action string, fn func(context.Context, string, []string, string, io.Writer, []string) dockerx.Result, gitSyncOut string) (string, error) {
	dir := p.AppSourcePath(context.Background(), id)
	r := p.GetDeployRun(id)
	r.Mu.Lock()
	if r.Running {
		activeJobID := r.JobID
		r.Mu.Unlock()
		return "", fmt.Errorf("busy: deployment job %q is already in progress for app %q. Poll deploy_status with job_id=%q then retry once finished", activeJobID, id, activeJobID)
	}
	jobID := fmt.Sprintf("job_%s_%d", id, time.Now().UnixNano()/1e6)
	r.JobID = jobID
	r.Running = true
	r.Action = action
	r.Output.Reset()
	r.LineCarry = nil
	r.OK = false
	r.FinishedAt = time.Time{}
	if s := strings.TrimSpace(gitSyncOut); s != "" {
		r.writeTimestampedLineLocked("[git sync]")
		r.writeTimestampedBlockLocked(s)
		r.Output.WriteByte('\n')
	}
	r.writeTimestampedLineLocked(fmt.Sprintf("Starting %s — docker compose is running in the background (builds may take several minutes).", action))
	r.writeTimestampedLineLocked("----------------------------------------")
	r.Mu.Unlock()

	p.deployMu.Lock()
	if p.deployJobs == nil {
		p.deployJobs = make(map[string]*DeployJobRecord)
	}
	jobRec := &DeployJobRecord{
		JobID:     jobID,
		AppID:     id,
		Action:    action,
		Running:   true,
		CreatedAt: time.Now(),
	}
	p.deployJobs[jobID] = jobRec
	pruneDeployJobsLocked(p.deployJobs, time.Now())
	p.deployMu.Unlock()

	go func() {
		runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		dockerConfigPath := filepath.Join(p.Store.ReservedPath(id), ".docker")
		if _, err := os.Stat(filepath.Join(dockerConfigPath, "config.json")); err == nil {
			runCtx = context.WithValue(runCtx, "docker_config", dockerConfigPath)
		}
		stream := &deployRunWriter{r: r}
		envFiles := p.ComposeEnvFiles(runCtx, id)

		isDeployAction := (action == "Deploy" || action == "Redeploy (pull + up)" || strings.HasPrefix(action, "Webhook") || action == "Redeploy")

		var res dockerx.Result
		var deployedSlot, commitSHA, panelEnv string

		if isDeployAction {
			app, _ := p.DB.GetApp(runCtx, id)
			currentSlot := strings.TrimSpace(app.ActiveSlot)
			pinnedSlot := strings.TrimSpace(app.PinnedSlot)
			isPinnedMode := pinnedSlot == "blue" || pinnedSlot == "green"

			targetSlot := "green"
			if isPinnedMode {
				currentSlot = pinnedSlot
				if pinnedSlot == "green" {
					targetSlot = "blue"
				} else {
					targetSlot = "green"
				}
			} else {
				if currentSlot == "green" {
					targetSlot = "blue"
				} else if currentSlot == "" {
					targetSlot = "blue"
				}
			}
			deployedSlot = targetSlot

			bindings, syncErr := p.SyncAppSlotComposeCtx(runCtx, id, targetSlot, isPinnedMode)
			if syncErr != nil {
				r.logLine("[error] Failed to generate slot compose: " + syncErr.Error())
			}
			slotProject := p.SlotProjectName(app, id, targetSlot)
			slotPaths := p.EffectiveComposePathsForSlot(runCtx, app, id, targetSlot)

			// Direct host-bound ports (DB/TCP/UDP) cannot overlap between Blue and Green slots,
			// and databases / other servers that own a shared persistent volume must never run in
			// two slots at once. Pull/build first while the active slot still serves, then stop the
			// old slot and enforce a hard zero-running barrier before starting the new slot.
			hasDirectPort := false
			for _, b := range bindings {
				if b.Direct {
					hasDirectPort = true
					break
				}
			}

			var stateful []string
			var baseCompose []byte
			if base, _, ok := p.EffectiveBaseCompose(runCtx, app, id); ok {
				baseCompose = base
				stateful = caddy.StatefulServices(base)
			}
			blocked := false
			stoppedPrevious := false
			usedPreBuild := false
			if len(stateful) > 0 && isPinnedMode {
				blocked = true
				r.logLine(fmt.Sprintf("[stateful] ✖ Preview slot not started: %s keep(s) data in a shared volume, and a preview would run a second copy on the same data. Unpin the app to deploy.", strings.Join(stateful, ", ")))
				res = dockerx.Result{OK: false, Output: "preview slot refused: stateful services " + strings.Join(stateful, ", ")}
			} else if !isPinnedMode && (len(stateful) > 0 || hasDirectPort) {
				usedPreBuild = true
				if len(stateful) > 0 {
					r.logLine(fmt.Sprintf("[stateful] %s keep(s) data in a shared volume and must run once. Building first; the previous slot stops right before the new one starts.", strings.Join(stateful, ", ")))
				} else {
					r.logLine("[ports] Preparing target slot images before releasing direct host-bound ports from previous stack...")
				}
				if action == "Redeploy (pull + up)" || strings.HasPrefix(action, "Webhook") {
					if pullRes := dockerx.ComposePull(runCtx, dir, slotPaths, slotProject, stream, envFiles); !pullRes.OK {
						blocked = true
						res = pullRes
						r.logLine("[stateful] ✖ Image pull failed. The running slot was not touched.")
					}
				}
				if !blocked {
					if bres := dockerx.ComposeBuild(runCtx, dir, slotPaths, slotProject, stream, envFiles); !bres.OK {
						blocked = true
						res = bres
						r.logLine("[stateful] ✖ Build failed. The running slot was not touched.")
					}
				}
				if !blocked {
					if hasDirectPort && len(stateful) == 0 {
						r.logLine("[ports] Releasing direct host-bound ports from previous stack before deploying target slot...")
					}
					for _, otherSlot := range []string{"blue", "green"} {
						if otherSlot == targetSlot {
							continue
						}
						prevProj := p.SlotProjectName(app, id, otherSlot)
						prevPaths := p.EffectiveComposePathsForSlot(runCtx, app, id, otherSlot)
						_ = dockerx.ComposeDown(runCtx, dir, prevPaths, prevProj, nil, envFiles)
						_ = dockerapi.RemoveContainersByComposeProject(runCtx, prevProj)
					}
					p.StopOtherComposeStacks(runCtx, app, id, slotProject)
					stoppedPrevious = currentSlot != ""
					if len(stateful) > 0 {
						if berr := p.waitForOtherSlotsStopped(runCtx, app, id, targetSlot, slotProject, 10*time.Second); berr != nil {
							blocked = true
							res = dockerx.Result{OK: false, Output: berr.Error()}
							r.logLine("[stateful] ✖ " + berr.Error())
						}
					}
				}
			}

			if blocked {
				// nothing started; the active slot keeps serving
			} else if isPinnedMode {
				r.logLine(fmt.Sprintf("[pinned-mode] Production is pinned on Slot %s. Deploying preview release to Slot %s...", pinnedSlot, targetSlot))
			} else {
				r.logLine(fmt.Sprintf("[zero-downtime] Deploying Slot %s (active production: %s)...", targetSlot, currentSlot))
			}
			if !blocked {
				if usedPreBuild {
					res = dockerx.ComposeUpNoBuild(runCtx, dir, slotPaths, slotProject, stream, envFiles)
				} else {
					res = fn(runCtx, dir, slotPaths, slotProject, stream, envFiles)
				}
			}

			if res.OK {
				r.logLine("[readiness] Verifying health and socket readiness...")
				domains, _ := p.DB.ListAppDomains(runCtx, id)

				rows, psRes := dockerx.ComposePS(runCtx, dir, slotPaths, slotProject, envFiles)
				if psRes.OK && len(rows) > 0 {
					for _, row := range rows {
						targetPorts, skipHTTP := resolveServiceReadinessTarget(row.Service, len(rows), domains, bindings, baseCompose)
						if err := p.ProbeContainerReadiness(runCtx, ReadinessProbeOptions{
							ContainerName:           row.Name,
							TargetPorts:             targetPorts,
							SkipHTTP:                skipHTTP,
							AllowRunningWithoutPort: true,
							Timeout:                 60 * time.Second,
							LogW:                    stream,
						}); err != nil {
							r.logLine(fmt.Sprintf("[readiness] ✖ Probe failed for %s: %v. Aborting deployment, active slot %s untouched.", row.Name, err, currentSlot))
							_ = dockerx.ComposeDown(runCtx, dir, slotPaths, slotProject, nil, envFiles)
							res.OK = false
							break
						}
					}
				}

				if res.OK {
					if isPinnedMode {
						// Keep active_slot pinned, update standby_slot to the preview slot, and leave both running!
						_ = p.DB.UpdateAppSlots(runCtx, id, pinnedSlot, targetSlot)
						r.logLine(fmt.Sprintf("[pinned-mode] ✓ Preview slot %s is live and healthy! Production remains pinned on slot %s.", targetSlot, pinnedSlot))
						p.syncProxyCutoverForDeploy(runCtx, id, targetSlot, "app_preview", r)
						p.triggerRootCaddySync()
						go func() {
							bg, cancel := context.WithTimeout(context.Background(), 20*time.Second)
							defer cancel()
							_ = dockerapi.PruneDanglingImages(bg)
						}()
					} else {
						_ = p.DB.UpdateAppSlots(runCtx, id, targetSlot, currentSlot)
						r.logLine(fmt.Sprintf("[zero-downtime] ✓ Atomic cutover completed. Active slot is now %s.", targetSlot))
						// Cutover file-rendered proxies (Angie/Ferron) BEFORE stopping the previous slot so live traffic never hits a dead upstream (503).
						p.syncProxyCutoverForDeploy(runCtx, id, targetSlot, "app_cutover", r)
						// Tear down every other compose project candidate (blue/green/legacy) so only targetSlot runs
						for _, otherSlot := range []string{"blue", "green"} {
							if otherSlot == targetSlot {
								continue
							}
							r.logLine(fmt.Sprintf("[connection-draining] Stopping inactive slot %s so proxy only routes to %s...", otherSlot, targetSlot))
							prevProj := p.SlotProjectName(app, id, otherSlot)
							prevPaths := p.EffectiveComposePathsForSlot(runCtx, app, id, otherSlot)
							_ = dockerx.ComposeDown(runCtx, dir, prevPaths, prevProj, nil, envFiles)
							_ = dockerapi.RemoveContainersByComposeProject(runCtx, prevProj)
							r.logLine(fmt.Sprintf("[connection-draining] Slot %s stopped cleanly.", otherSlot))
						}
						p.StopOtherComposeStacks(runCtx, app, id, slotProject)
						p.triggerRootCaddySync()
						go func() {
							bg, cancel := context.WithTimeout(context.Background(), 20*time.Second)
							defer cancel()
							_ = dockerapi.PruneDanglingImages(bg)
						}()
					}
				}
			} else if !blocked {
				r.logLine("[zero-downtime] Compose build/up failed on target slot. Keeping active slot running.")
				_ = dockerx.ComposeDown(runCtx, dir, slotPaths, slotProject, nil, envFiles)
			}

			// Restore DB port allocations to the live active slot if the deploy failed/aborted.
			if !res.OK {
				if currentSlot != "" {
					_, _ = p.SyncAppSlotComposeCtx(runCtx, id, currentSlot, false)
				} else {
					_ = p.DB.ReleaseAppPorts(runCtx, id)
				}
				// The previous slot was stopped for its database; bring it back.
				if stoppedPrevious {
					r.logLine(fmt.Sprintf("[stateful] Restarting the previous slot %s...", currentSlot))
					prevProj := p.SlotProjectName(app, id, currentSlot)
					prevPaths := p.EffectiveComposePathsForSlot(runCtx, app, id, currentSlot)
					if up := dockerx.ComposeUpNoBuild(runCtx, dir, prevPaths, prevProj, stream, envFiles); up.OK {
						r.logLine(fmt.Sprintf("[stateful] ✓ Slot %s is running again.", currentSlot))
					} else {
						r.logLine(fmt.Sprintf("[stateful] ✖ Could not restart slot %s; start the app again from the panel.", currentSlot))
					}
				}
				p.syncProxyCutoverForDeploy(runCtx, id, currentSlot, "app_rollback_ports", r)
				p.triggerRootCaddySync()
			}

			if cfg, err := p.DB.GetAppGitConfig(runCtx, id); err == nil {
				commitSHA = cfg.LastDeployRef
			}
			panelEnv, _ = p.DB.GetPanelEnv(runCtx, id)
		} else {
			res = fn(runCtx, dir, composePaths, project, stream, envFiles)
			if action == "Stop" {
				app, _ := p.DB.GetApp(runCtx, id)
				if app.StandbySlot != "" {
					standbyProj := p.SlotProjectName(app, id, app.StandbySlot)
					standbyPaths := p.EffectiveComposePathsForSlot(runCtx, app, id, app.StandbySlot)
					_ = dockerx.ComposeDown(runCtx, dir, standbyPaths, standbyProj, nil, envFiles)
				}
			}
			if res.OK {
				_ = p.ProxySync(runCtx, proxy.Reason{Kind: "app_lifecycle", ID: id, Detail: action})
				p.triggerRootCaddySync()
			}
		}

		r.Mu.Lock()
		r.flushLogLineCarryLocked()
		if res.OK {
			r.writeTimestampedLineLocked("Compose command finished successfully.")
		} else {
			r.writeTimestampedLineLocked("Compose exited with a non-zero status (see output above).")
		}
		r.writeTimestampedLineLocked("----------------------------------------")
		saved := r.Output.String()
		now := time.Now()
		r.Running = false
		r.OK = res.OK
		r.FinishedAt = now
		r.Mu.Unlock()

		p.deployMu.Lock()
		if jobRec != nil {
			jobRec.Running = false
			jobRec.OK = res.OK
			jobRec.Output = saved
			jobRec.FinishedAt = now
		}
		p.deployMu.Unlock()

		if isDeployAction {
			_ = p.DB.InsertDeployLogWithSnapshot(context.Background(), id, action, res.OK, saved, deployedSlot, commitSHA, "", panelEnv)
		} else {
			_ = p.DB.InsertDeployLog(context.Background(), id, action, res.OK, saved)
		}

		if res.OK {
			p.InvalidateAfterAppDeployChange(id)
		} else {
			p.InvalidateAfterDockerChange()
		}
	}()
	return jobID, nil
}

func (p *Panel) syncProxyCutoverForDeploy(ctx context.Context, appID, slot, kind string, r *DeployRun) {
	if p.isCaddyEngine() {
		return
	}
	res, err := p.ProxySyncNow(ctx, proxy.Reason{Kind: kind, ID: appID, Detail: slot}, false)
	if r == nil {
		return
	}
	r.Mu.Lock()
	defer r.Mu.Unlock()
	if err != nil {
		r.writeTimestampedLineLocked(fmt.Sprintf("[proxy] WARN: %s sync failed after cutover to slot %s: %v", p.ProxyEngine(), slot, err))
		return
	}
	r.writeTimestampedLineLocked(fmt.Sprintf("[proxy] ✓ Synced %s upstream to slot %s (gen %s).", p.ProxyEngine(), slot, res.Generation))
}
