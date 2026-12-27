package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"panel/internal/db"
	"panel/internal/runutil"

	"github.com/gofiber/fiber/v2"
)

const (
	settingPanelUpdateState   = "panel_update_state"
	panelUpdateContainerName  = "panel"
	panelUpdaterHelperName    = "nextdeploy-panel-updater"
	panelRollbackImageTag     = "nextdeploy-rollback:previous"
	panelUpdateResultFilename = "panel-update-result.json"
	minPanelUpdateDiskBytes   = int64(1024 * 1024 * 1024) // 1 GiB
)

var (
	panelVersionMu sync.RWMutex
	panelVersion   = "dev"

	rePanelUpdateTag = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)
	reServicesLine   = regexp.MustCompile(`^([ \t]*)services\s*:(\s*#.*)?$`)
	rePanelLine      = regexp.MustCompile(`^([ \t]*)panel\s*:(\s*#.*)?$`)
	reImageLine      = regexp.MustCompile(`^([ \t]*image\s*:\s*)([^#\r\n]*?)(\s*(#.*)?)$`)
)

// SetPanelVersion records the running panel binary version injected by main.
func SetPanelVersion(v string) {
	panelVersionMu.Lock()
	defer panelVersionMu.Unlock()
	if strings.TrimSpace(v) == "" {
		panelVersion = "dev"
		return
	}
	panelVersion = strings.TrimSpace(v)
}

// GetPanelVersion returns the running panel binary version.
func GetPanelVersion() string {
	panelVersionMu.RLock()
	defer panelVersionMu.RUnlock()
	return panelVersion
}

// PanelUpdateState tracks the latest self-update request and terminal outcome.
type PanelUpdateState struct {
	Status        string `json:"status"` // idle | starting | succeeded | already_current | rolled_back | rollback_failed | failed
	TargetVersion string `json:"target_version,omitempty"`
	TargetRef     string `json:"target_ref,omitempty"`
	FromVersion   string `json:"from_version,omitempty"`
	ToVersion     string `json:"to_version,omitempty"`
	OldImageID    string `json:"old_image_id,omitempty"`
	NewImageID    string `json:"new_image_id,omitempty"`
	OldImageRef   string `json:"old_image_ref,omitempty"`
	DBBackup      string `json:"db_backup,omitempty"`
	ComposeBackup string `json:"compose_backup,omitempty"`
	DBRestored    bool   `json:"db_restored,omitempty"`
	Error         string `json:"error,omitempty"`
	StartedAt     string `json:"started_at,omitempty"`
	FinishedAt    string `json:"finished_at,omitempty"`
}

type panelContainerMeta struct {
	ImageID     string
	ImageRef    string
	Project     string
	ConfigFiles string
	ComposeHost string
	DataHost    string
}

func panelDataDir() string {
	d := strings.TrimSpace(os.Getenv("DATA_DIR"))
	if d == "" {
		return "./data"
	}
	return d
}

func panelUpdateResultPath() string {
	return filepath.Join(panelDataDir(), panelUpdateResultFilename)
}

func validatePanelUpdateTarget(target string) error {
	t := strings.TrimSpace(target)
	if t == "latest" {
		return nil
	}
	m := rePanelUpdateTag.FindStringSubmatch(t)
	if m == nil {
		return fmt.Errorf("invalid version %q: expected \"latest\" or \"vX.Y.Z\"", t)
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	// Pre-v2.9.15 binaries ignore unknown CLI args and start a full panel server during the smoke test.
	if maj < 2 || (maj == 2 && (min < 9 || (min == 9 && pat < 15))) {
		return fmt.Errorf("version %s is not supported as an automated target (minimum v2.9.15)", t)
	}
	return nil
}

func imageRepoFromRef(ref string) (string, error) {
	r := strings.TrimSpace(ref)
	if r == "" {
		return "", errors.New("current panel image ref is empty")
	}
	if strings.Contains(r, "${") {
		return "", fmt.Errorf("current panel image ref %q uses variable interpolation (unsupported in v1)", r)
	}
	if at := strings.IndexByte(r, '@'); at >= 0 {
		r = r[:at]
	} else {
		lastSlash := strings.LastIndexByte(r, '/')
		lastColon := strings.LastIndexByte(r, ':')
		if lastColon > lastSlash {
			r = r[:lastColon]
		}
	}
	r = strings.TrimSpace(r)
	if r == "" {
		return "", fmt.Errorf("could not extract image repository from %q", ref)
	}
	return r, nil
}

// RewriteComposePanelImage updates only services.panel.image in a Docker Compose
// file while preserving comments, indentation, and line endings. It refuses
// interpolated (${...}) values or ambiguous/missing definitions.
func RewriteComposePanelImage(raw, newRef string) (updated string, oldRef string, err error) {
	if strings.TrimSpace(newRef) == "" || strings.ContainsAny(newRef, "\r\n \t'\"") {
		return "", "", fmt.Errorf("invalid target image reference %q", newRef)
	}

	lineSep := "\n"
	if strings.Contains(raw, "\r\n") {
		lineSep = "\r\n"
	}
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	inServices := false
	servicesIndent := -1
	inPanel := false
	panelIndent := -1
	replaced := 0

	leadingIndent := func(s string) int {
		n := 0
		for _, ch := range s {
			if ch == ' ' {
				n++
			} else if ch == '\t' {
				n += 2
			} else {
				break
			}
		}
		return n
	}

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		ind := leadingIndent(line)

		if !inServices {
			if reServicesLine.MatchString(line) && ind == 0 {
				inServices = true
				servicesIndent = ind
			}
			continue
		}
		if ind <= servicesIndent {
			inServices = false
			inPanel = false
			continue
		}

		if !inPanel {
			if rePanelLine.MatchString(line) {
				inPanel = true
				panelIndent = ind
			}
			continue
		}
		if ind <= panelIndent {
			inPanel = false
			if rePanelLine.MatchString(line) {
				inPanel = true
				panelIndent = ind
			}
			continue
		}

		if m := reImageLine.FindStringSubmatch(line); m != nil {
			val := strings.TrimSpace(m[2])
			unquoted := strings.Trim(val, `"'`)
			if strings.Contains(unquoted, "${") {
				return "", "", fmt.Errorf("services.panel.image uses variable interpolation (%s), which is unsupported in v1", val)
			}
			oldRef = unquoted
			lines[i] = m[1] + newRef + m[3]
			replaced++
		}
	}

	if replaced == 0 {
		return "", "", errors.New("services.panel.image not found in compose file")
	}
	if replaced > 1 {
		return "", "", fmt.Errorf("found %d services.panel.image entries in compose file; refusing ambiguous rewrite", replaced)
	}
	return strings.Join(lines, lineSep), oldRef, nil
}

func (p *Panel) hasActiveOperations() string {
	p.deployMu.Lock()
	if len(p.deployRuns) > 0 {
		p.deployMu.Unlock()
		return "an app deployment is currently running"
	}
	p.deployMu.Unlock()

	p.backupRestoreMu.Lock()
	for appID, st := range p.BackupRestoreState {
		if st.ActiveHistoryID != 0 {
			p.backupRestoreMu.Unlock()
			return fmt.Sprintf("a backup restore is currently running for app %s", appID)
		}
	}
	p.backupRestoreMu.Unlock()

	activeVol := ""
	p.VolRestoreActive.Range(func(k, v any) bool {
		activeVol = fmt.Sprint(k)
		return false
	})
	if activeVol != "" {
		return fmt.Sprintf("a volume restore is currently running (%s)", activeVol)
	}
	return ""
}

func inspectPanelContainer(ctx context.Context) (*panelContainerMeta, error) {
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		return nil, errors.New("standalone mode is not supported for automated panel updates in v1 (docker socket unavailable)")
	}
	res := runutil.Run(ctx, "", nil, "docker", "inspect", panelUpdateContainerName)
	if !res.OK {
		return nil, fmt.Errorf("container %q could not be inspected (standalone/custom setup unsupported): %s", panelUpdateContainerName, strings.TrimSpace(res.Output))
	}
	var arr []struct {
		Image  string `json:"Image"`
		Config struct {
			Image  string            `json:"Image"`
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		Mounts []struct {
			Destination string `json:"Destination"`
			Source      string `json:"Source"`
		} `json:"Mounts"`
	}
	if err := json.Unmarshal([]byte(res.Output), &arr); err != nil || len(arr) == 0 {
		return nil, errors.New("failed to parse docker inspect output for panel container")
	}
	insp := arr[0]
	cfgFiles := strings.TrimSpace(insp.Config.Labels["com.docker.compose.project.config_files"])
	if cfgFiles == "" {
		return nil, errors.New("panel container is missing com.docker.compose.project.config_files label")
	}
	if strings.Contains(cfgFiles, ",") {
		return nil, fmt.Errorf("multi-file compose stacks (%s) are not supported in v1", cfgFiles)
	}

	meta := &panelContainerMeta{
		ImageID:     strings.TrimSpace(insp.Image),
		ImageRef:    strings.TrimSpace(insp.Config.Image),
		Project:     strings.TrimSpace(insp.Config.Labels["com.docker.compose.project"]),
		ConfigFiles: filepath.Clean(cfgFiles),
	}
	for _, m := range insp.Mounts {
		dst := filepath.ToSlash(filepath.Clean(strings.TrimSpace(m.Destination)))
		src := filepath.Clean(strings.TrimSpace(m.Source))
		if dst == panelStackComposeContainerPath {
			meta.ComposeHost = src
		} else if dst == "/data" {
			meta.DataHost = src
		}
	}
	if meta.ComposeHost == "" {
		return nil, fmt.Errorf("panel container does not bind-mount the compose file at %s", panelStackComposeContainerPath)
	}
	if meta.DataHost == "" {
		return nil, errors.New("panel container does not bind-mount /data")
	}
	if meta.Project == "" {
		meta.Project = rootStackComposeProjectName(filepath.Dir(meta.ComposeHost))
	}
	return meta, nil
}

func isUpdaterContainerRunning(ctx context.Context) bool {
	res := runutil.Run(ctx, "", nil, "docker", "inspect", "--format", "{{.State.Running}}", panelUpdaterHelperName)
	return res.OK && strings.TrimSpace(res.Output) == "true"
}

func (p *Panel) loadPanelUpdateState(ctx context.Context) PanelUpdateState {
	var st PanelUpdateState
	if p.DB != nil {
		if raw := strings.TrimSpace(p.DB.GetSetting(ctx, settingPanelUpdateState)); raw != "" {
			_ = json.Unmarshal([]byte(raw), &st)
		}
	}
	if raw, err := os.ReadFile(panelUpdateResultPath()); err == nil && len(raw) > 0 {
		var fileSt PanelUpdateState
		if json.Unmarshal(raw, &fileSt) == nil && fileSt.Status != "" {
			// Prefer the helper's terminal result file when newer or while DB hasn't reconciled yet.
			if st.Status == "" || st.Status == "starting" || (fileSt.FinishedAt != "" && fileSt.FinishedAt >= st.FinishedAt) {
				st = fileSt
			}
		}
	}
	if st.Status == "" {
		st.Status = "idle"
	}
	return st
}

func (p *Panel) savePanelUpdateState(ctx context.Context, st PanelUpdateState) {
	if p.DB != nil {
		if b, err := json.Marshal(st); err == nil {
			_ = p.DB.SetSetting(ctx, settingPanelUpdateState, string(b))
		}
	}
}

func writePanelUpdateResultFile(path string, st PanelUpdateState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (p *Panel) reconcilePanelUpdateResult() {
	if p.DB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	raw, err := os.ReadFile(panelUpdateResultPath())
	if err != nil || len(raw) == 0 {
		return
	}
	var fileSt PanelUpdateState
	if json.Unmarshal(raw, &fileSt) != nil || fileSt.Status == "" {
		return
	}
	var dbSt PanelUpdateState
	if cur := strings.TrimSpace(p.DB.GetSetting(ctx, settingPanelUpdateState)); cur != "" {
		_ = json.Unmarshal([]byte(cur), &dbSt)
	}
	if fileSt.Status == "starting" {
		// Wait: if panel just booted and helper already exited without writing a terminal file, keep status visible.
		return
	}
	if dbSt.Status == fileSt.Status && dbSt.FinishedAt == fileSt.FinishedAt {
		return
	}
	p.savePanelUpdateState(ctx, fileSt)
	if fileSt.Status == "succeeded" || fileSt.Status == "rolled_back" || fileSt.Status == "rollback_failed" {
		detail := fmt.Sprintf("panel update %s: %s -> %s (db_restored=%v)", fileSt.Status, fileSt.FromVersion, fileSt.TargetVersion, fileSt.DBRestored)
		if fileSt.Error != "" {
			detail += " err=" + fileSt.Error
		}
		p.RecordAuditLog(nil, "panel_update_"+fileSt.Status, "system", "panel", detail)
		log.Printf("%s", detail)
	}
}

func (p *Panel) backupSQLiteOnline(ctx context.Context, dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(dstPath)
	quoted := "'" + strings.ReplaceAll(dstPath, "'", "''") + "'"
	if _, err := p.DB.DB().ExecContext(ctx, "VACUUM INTO "+quoted); err != nil {
		return fmt.Errorf("VACUUM INTO %s: %w", dstPath, err)
	}
	if err := os.Chmod(dstPath, 0o600); err != nil {
		return fmt.Errorf("chmod backup %s: %w", dstPath, err)
	}
	return nil
}

// APISystemVersion returns the running panel version and update mode details.
// GET /api/v1/system/version
func (p *Panel) APISystemVersion(c *fiber.Ctx) error {
	u, ok := currentUser(c)
	resp := fiber.Map{
		"version": GetPanelVersion(),
	}
	if ok && u.Role == db.RoleAdmin {
		ctx, cancel := context.WithTimeout(c.UserContext(), 5*time.Second)
		defer cancel()
		if meta, err := inspectPanelContainer(ctx); err == nil {
			resp["mode"] = "docker-compose"
			resp["install_dir"] = filepath.Dir(meta.ComposeHost)
			resp["compose_file"] = meta.ComposeHost
			resp["image_ref"] = meta.ImageRef
			resp["image_id"] = meta.ImageID
		} else {
			resp["mode"] = "unsupported"
			resp["mode_reason"] = err.Error()
		}
		resp["update_state"] = p.loadPanelUpdateState(ctx)
	}
	return c.JSON(resp)
}

// APISystemUpdateStatus returns the current/last self-update status.
// GET /api/v1/system/update/status?wait_seconds=N
func (p *Panel) APISystemUpdateStatus(c *fiber.Ctx) error {
	u, ok := currentUser(c)
	if !ok || u.Role != db.RoleAdmin {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "forbidden: admin role required"})
	}
	waitSec := c.QueryInt("wait_seconds", 0)
	if waitSec < 0 {
		waitSec = 0
	} else if waitSec > 30 {
		waitSec = 30
	}

	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
	for {
		ctx, cancel := context.WithTimeout(c.UserContext(), 5*time.Second)
		st := p.loadPanelUpdateState(ctx)
		running := isUpdaterContainerRunning(ctx)
		cancel()

		if st.Status != "starting" || !running || time.Now().After(deadline) {
			return c.JSON(fiber.Map{
				"version":         GetPanelVersion(),
				"updater_running": running,
				"state":           st,
			})
		}
		time.Sleep(1500 * time.Millisecond)
	}
}

// APISystemUpdate triggers a safe, detached Docker Compose self-update of the
// running NextDeploy panel with online SQLite backup, smoke test, and automatic
// rollback. Admin role + AllowServerExec API token scope are required.
// POST /api/v1/system/update
func (p *Panel) APISystemUpdate(c *fiber.Ctx) error {
	u, ok := currentUser(c)
	if !ok || u.Role != db.RoleAdmin {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "forbidden: panel update requires admin role"})
	}
	if tok, ok := c.Locals("api_token").(db.APIToken); ok && tok.ID > 0 {
		if !tok.AllowServerExec {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
				"error": "permission denied: panel update requires 'Allow Server Exec' on this API token (CLI Sessions -> /cli-sessions)",
			})
		}
	}

	var req struct {
		Version string `json:"version"`
		Force   bool   `json:"force"`
	}
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid JSON body"})
	}
	target := strings.TrimSpace(req.Version)
	if target == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "version is required (\"latest\" or \"vX.Y.Z\")"})
	}
	if err := validatePanelUpdateTarget(target); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
	}

	if busy := p.hasActiveOperations(); busy != "" {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "refusing update: " + busy})
	}

	inspCtx, inspCancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	meta, err := inspectPanelContainer(inspCtx)
	updaterRunning := isUpdaterContainerRunning(inspCtx)
	inspCancel()
	if err != nil {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": err.Error()})
	}
	if updaterRunning {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "a panel update is already in progress (" + panelUpdaterHelperName + " is running)"})
	}

	if freeBytes, derr := p.HostFreeDiskBytes(c.UserContext()); derr == nil && freeBytes > 0 && freeBytes < minPanelUpdateDiskBytes {
		return c.Status(fiber.StatusInsufficientStorage).JSON(fiber.Map{
			"error": fmt.Sprintf("insufficient free disk space for update (%d MiB free, need at least 1024 MiB)", freeBytes/(1024*1024)),
		})
	}

	// Read and pre-validate compose rewrite before pulling anything.
	rawCompose, err := os.ReadFile(panelStackComposeContainerPath)
	if err != nil {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": fmt.Sprintf("read compose file %s: %v", panelStackComposeContainerPath, err)})
	}
	repo, err := imageRepoFromRef(meta.ImageRef)
	if err != nil {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": err.Error()})
	}
	targetRef := repo + ":" + target
	if _, _, err := RewriteComposePanelImage(string(rawCompose), targetRef); err != nil {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": err.Error()})
	}

	p.rootApplyMu.Lock()
	defer p.rootApplyMu.Unlock()

	curVersion := GetPanelVersion()

	// Pull target image.
	pullCtx, pullCancel := context.WithTimeout(c.UserContext(), 5*time.Minute)
	pullRes := runutil.Run(pullCtx, "", nil, "docker", "pull", targetRef)
	pullCancel()
	if !pullRes.OK {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"error": fmt.Sprintf("docker pull %s failed: %s", targetRef, strings.TrimSpace(pullRes.Output)),
		})
	}

	idCtx, idCancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	idRes := runutil.Run(idCtx, "", nil, "docker", "image", "inspect", "--format", "{{.Id}}", targetRef)
	idCancel()
	if !idRes.OK || strings.TrimSpace(idRes.Output) == "" {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": fmt.Sprintf("inspect pulled image %s failed: %s", targetRef, strings.TrimSpace(idRes.Output)),
		})
	}
	newImageID := strings.TrimSpace(idRes.Output)

	if newImageID == meta.ImageID && !req.Force {
		st := PanelUpdateState{
			Status:        "already_current",
			TargetVersion: target,
			TargetRef:     targetRef,
			FromVersion:   curVersion,
			ToVersion:     curVersion,
			OldImageID:    meta.ImageID,
			NewImageID:    newImageID,
			FinishedAt:    time.Now().UTC().Format(time.RFC3339),
		}
		p.savePanelUpdateState(c.UserContext(), st)
		p.RecordAuditLog(c, "panel_update_noop", "system", "panel", fmt.Sprintf("panel already at %s (%s)", targetRef, curVersion))
		return c.JSON(st)
	}

	// Smoke test the new image's `version` subcommand with a strict 20s timeout.
	smokeCtx, smokeCancel := context.WithTimeout(c.UserContext(), 20*time.Second)
	smokeRes := runutil.Run(smokeCtx, "", nil, "docker", "run", "--rm", "--entrypoint", "/usr/local/bin/panel", newImageID, "version")
	smokeCancel()
	smokeVer := strings.TrimSpace(smokeRes.Output)
	if !smokeRes.OK || smokeVer == "" || strings.Contains(smokeVer, "\n") {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": fmt.Sprintf("smoke test for %s failed (refusing swap): %s", targetRef, strings.TrimSpace(smokeRes.Output)),
		})
	}

	// Create online SQLite backup (VACUUM INTO, 0600) and compose backup (0600).
	ts := time.Now().UTC().Format("20060102T150405Z")
	backupsDir := filepath.Join(panelDataDir(), "backups")
	dbBackupContainer := filepath.Join(backupsDir, "panel-pre-update-"+ts+".db")
	dbBackupInHelper := "/data/backups/panel-pre-update-" + ts + ".db"
	composeBackupContainer := filepath.Join(backupsDir, "docker-compose-pre-update-"+ts+".yml")
	composeBackupInHelper := "/data/backups/docker-compose-pre-update-" + ts + ".yml"

	bakCtx, bakCancel := context.WithTimeout(c.UserContext(), 30*time.Second)
	bakErr := p.backupSQLiteOnline(bakCtx, dbBackupContainer)
	bakCancel()
	if bakErr != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "database backup failed: " + bakErr.Error()})
	}
	if err := os.WriteFile(composeBackupContainer, rawCompose, 0o600); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "compose backup failed: " + err.Error()})
	}

	// Tag current image for rollback before swapping.
	tagCtx, tagCancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	tagRes := runutil.Run(tagCtx, "", nil, "docker", "tag", meta.ImageID, panelRollbackImageTag)
	tagCancel()
	if !tagRes.OK {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "tag rollback image failed: " + strings.TrimSpace(tagRes.Output)})
	}

	// Remove any previous exited updater container (we already verified it is not running).
	rmCtx, rmCancel := context.WithTimeout(c.UserContext(), 10*time.Second)
	_ = runutil.Run(rmCtx, "", nil, "docker", "rm", "-f", panelUpdaterHelperName)
	rmCancel()

	startState := PanelUpdateState{
		Status:        "starting",
		TargetVersion: smokeVer,
		TargetRef:     targetRef,
		FromVersion:   curVersion,
		OldImageID:    meta.ImageID,
		NewImageID:    newImageID,
		OldImageRef:   meta.ImageRef,
		DBBackup:      dbBackupContainer,
		ComposeBackup: composeBackupContainer,
		StartedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	p.savePanelUpdateState(c.UserContext(), startState)
	if err := writePanelUpdateResultFile(panelUpdateResultPath(), startState); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "write update state file: " + err.Error()})
	}

	hostInstallDir := filepath.Dir(meta.ComposeHost)
	args := []string{
		"run", "-d", "--name", panelUpdaterHelperName,
		"--entrypoint", "sh",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", hostInstallDir + ":" + hostInstallDir,
		"-v", meta.DataHost + ":/data",
		"-e", "COMPOSE_FILE=" + meta.ComposeHost,
		"-e", "INSTALL_DIR=" + hostInstallDir,
		"-e", "PROJECT=" + meta.Project,
		"-e", "NEW_REF=" + targetRef,
		"-e", "NEW_ID=" + newImageID,
		"-e", "OLD_ID=" + meta.ImageID,
		"-e", "OLD_REF=" + meta.ImageRef,
		"-e", "FROM_VERSION=" + curVersion,
		"-e", "TARGET_VERSION=" + smokeVer,
		"-e", "COMPOSE_BACKUP=" + composeBackupInHelper,
		"-e", "DB_BACKUP=" + dbBackupInHelper,
		"-e", "RESULT_FILE=/data/" + panelUpdateResultFilename,
		"-e", "STARTED_AT=" + startState.StartedAt,
		meta.ImageID,
		"-c", panelUpdaterHelperScript,
	}

	launchCmd := append([]string{"docker"}, args...)
	launchCtx, launchCancel := context.WithTimeout(c.UserContext(), 20*time.Second)
	launchRes := runutil.Run(launchCtx, "", nil, launchCmd...)
	launchCancel()
	if !launchRes.OK {
		startState.Status = "failed"
		startState.Error = "failed to launch updater helper: " + strings.TrimSpace(launchRes.Output)
		startState.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		p.savePanelUpdateState(c.UserContext(), startState)
		_ = writePanelUpdateResultFile(panelUpdateResultPath(), startState)
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": startState.Error})
	}

	p.RecordAuditLog(c, "panel_update_start", "system", "panel", fmt.Sprintf("panel update started: %s -> %s (%s)", curVersion, smokeVer, targetRef))
	return c.Status(fiber.StatusAccepted).JSON(startState)
}

const panelUpdaterHelperScript = `set -u

write_result() {
  STATUS="$1"
  ERR_MSG="$2"
  DB_RESTORED="$3"
  TO_VER="$4"
  python3 - "$STATUS" "$ERR_MSG" "$DB_RESTORED" "$TO_VER" <<'PY'
import json, os, sys, datetime
status, err_msg, db_restored, to_ver = sys.argv[1], sys.argv[2], sys.argv[3] == "true", sys.argv[4]
path = os.environ["RESULT_FILE"]
tmp = path + ".tmp"
payload = {
    "status": status,
    "target_version": os.environ["TARGET_VERSION"],
    "target_ref": os.environ["NEW_REF"],
    "from_version": os.environ["FROM_VERSION"],
    "to_version": to_ver,
    "old_image_id": os.environ["OLD_ID"],
    "new_image_id": os.environ["NEW_ID"],
    "old_image_ref": os.environ["OLD_REF"],
    "db_backup": os.environ["DB_BACKUP"],
    "compose_backup": os.environ["COMPOSE_BACKUP"],
    "db_restored": db_restored,
    "error": err_msg,
    "started_at": os.environ["STARTED_AT"],
    "finished_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
}
with open(tmp, "w", encoding="utf-8") as f:
    json.dump(payload, f, indent=2)
    f.flush()
    os.fsync(f.fileno())
os.replace(tmp, path)
PY
}

rewrite_compose_inplace() {
  TARGET_IMAGE="$1"
  python3 - "$COMPOSE_FILE" "$TARGET_IMAGE" <<'PY'
import os, re, sys
path, new_ref = sys.argv[1], sys.argv[2]
with open(path, "r", encoding="utf-8") as f:
    raw = f.read()
sep = "\r\n" if "\r\n" in raw else "\n"
lines = raw.replace("\r\n", "\n").split("\n")
re_services = re.compile(r'^([ \t]*)services\s*:(\s*#.*)?$')
re_panel = re.compile(r'^([ \t]*)panel\s*:(\s*#.*)?$')
re_image = re.compile(r'^([ \t]*image\s*:\s*)([^#\r\n]*?)(\s*(#.*)?)$')
def indent(s):
    n = 0
    for ch in s:
        if ch == " ": n += 1
        elif ch == "\t": n += 2
        else: break
    return n
in_services = False
s_ind = -1
in_panel = False
p_ind = -1
replaced = 0
for i, line in enumerate(lines):
    t = line.strip()
    if not t or t.startswith("#"):
        continue
    ind = indent(line)
    if not in_services:
        if re_services.match(line) and ind == 0:
            in_services, s_ind = True, ind
        continue
    if ind <= s_ind:
        in_services = in_panel = False
        continue
    if not in_panel:
        if re_panel.match(line):
            in_panel, p_ind = True, ind
        continue
    if ind <= p_ind:
        in_panel = False
        if re_panel.match(line):
            in_panel, p_ind = True, ind
        continue
    m = re_image.match(line)
    if m:
        if "${" in m.group(2):
            sys.stderr.write("interpolated image unsupported\n")
            sys.exit(2)
        lines[i] = m.group(1) + new_ref + m.group(3)
        replaced += 1
if replaced != 1:
    sys.stderr.write(f"expected 1 services.panel.image, found {replaced}\n")
    sys.exit(2)
out = sep.join(lines)
with open(path, "r+", encoding="utf-8") as f:
    f.seek(0)
    f.write(out)
    f.truncate()
    f.flush()
    os.fsync(f.fileno())
PY
}

restore_compose_inplace() {
  python3 - "$COMPOSE_BACKUP" "$COMPOSE_FILE" <<'PY'
import os, sys
src, dst = sys.argv[1], sys.argv[2]
with open(src, "rb") as sf:
    data = sf.read()
with open(dst, "r+b") as df:
    df.seek(0)
    df.write(data)
    df.truncate()
    df.flush()
    os.fsync(df.fileno())
PY
}

wait_healthy() {
  EXPECT_ID="$1"
  MAX_SEC="$2"
  STREAK=0
  ELAPSED=0
  while [ "$ELAPSED" -lt "$MAX_SEC" ]; do
    CUR_ID=$(docker inspect --format '{{.Image}}' panel 2>/dev/null || echo "")
    if [ "$CUR_ID" = "$EXPECT_ID" ] && docker exec panel curl -sf --max-time 3 http://127.0.0.1:8080/api/panel/version >/dev/null 2>&1; then
      STREAK=$((STREAK + 1))
      if [ "$STREAK" -ge 3 ]; then
        return 0
      fi
    else
      STREAK=0
    fi
    sleep 2
    ELAPSED=$((ELAPSED + 2))
  done
  return 1
}

if ! rewrite_compose_inplace "$NEW_REF"; then
  write_result "failed" "failed to rewrite services.panel.image in place" "false" "$FROM_VERSION"
  exit 1
fi

if docker compose --project-directory "$INSTALL_DIR" -p "$PROJECT" -f "$COMPOSE_FILE" up -d --no-deps panel; then
  if wait_healthy "$NEW_ID" 120; then
    write_result "succeeded" "" "false" "$TARGET_VERSION"
    exit 0
  fi
  FAIL_REASON="new panel image did not pass health check within 120s"
else
  FAIL_REASON="docker compose up -d --no-deps panel failed"
fi

# Roll back compose file in place and retag previous image (unless it was a digest ref).
restore_compose_inplace || true
case "$OLD_REF" in
  *@*) ;;
  *) docker tag "$OLD_ID" "$OLD_REF" >/dev/null 2>&1 || true ;;
esac
docker compose --project-directory "$INSTALL_DIR" -p "$PROJECT" -f "$COMPOSE_FILE" up -d --no-deps panel >/dev/null 2>&1 || true

if wait_healthy "$OLD_ID" 60; then
  write_result "rolled_back" "$FAIL_REASON" "false" "$FROM_VERSION"
  exit 1
fi

# Last resort: old panel also failed to start (e.g. incompatible schema migration).
rm -f /data/panel.db-wal /data/panel.db-shm
cp -f "$DB_BACKUP" /data/panel.db
chmod 600 /data/panel.db
docker compose --project-directory "$INSTALL_DIR" -p "$PROJECT" -f "$COMPOSE_FILE" up -d --no-deps panel >/dev/null 2>&1 || true
if wait_healthy "$OLD_ID" 60; then
  write_result "rolled_back" "$FAIL_REASON (database restored from pre-update backup)" "true" "$FROM_VERSION"
  exit 1
fi

write_result "rollback_failed" "$FAIL_REASON; rollback and DB restore also failed health check" "true" "$FROM_VERSION"
exit 1
`
