package cmd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nd/internal/client"
	"nd/internal/ui"
)

var (
	rePanelTag        = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)
	panelLatestRelURL = "https://api.github.com/repos/masudranaxpert/NextDeploy/releases/latest"
)

type panelVersionResponse struct {
	Version     string                `json:"version"`
	Mode        string                `json:"mode,omitempty"`
	ModeReason  string                `json:"mode_reason,omitempty"`
	InstallDir  string                `json:"install_dir,omitempty"`
	ComposeFile string                `json:"compose_file,omitempty"`
	ImageRef    string                `json:"image_ref,omitempty"`
	ImageID     string                `json:"image_id,omitempty"`
	UpdateState *panelUpdateStateView `json:"update_state,omitempty"`
}

type panelUpdateStateView struct {
	Status        string `json:"status"`
	TargetVersion string `json:"target_version,omitempty"`
	TargetRef     string `json:"target_ref,omitempty"`
	FromVersion   string `json:"from_version,omitempty"`
	ToVersion     string `json:"to_version,omitempty"`
	OldImageID    string `json:"old_image_id,omitempty"`
	NewImageID    string `json:"new_image_id,omitempty"`
	DBRestored    bool   `json:"db_restored,omitempty"`
	Error         string `json:"error,omitempty"`
	StartedAt     string `json:"started_at,omitempty"`
	FinishedAt    string `json:"finished_at,omitempty"`
}

type panelUpdateStatusResponse struct {
	Version        string               `json:"version"`
	UpdaterRunning bool                 `json:"updater_running"`
	State          panelUpdateStateView `json:"state"`
}

type panelOps struct {
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
	fetch  func() (string, error)
	sleep  func(time.Duration)
	now    func() time.Time
}

func defaultPanelOps() *panelOps {
	return &panelOps{
		stdout: os.Stdout,
		stderr: os.Stderr,
		stdin:  os.Stdin,
		fetch:  fetchLatestPanelTag,
		sleep:  time.Sleep,
		now:    time.Now,
	}
}

func fetchLatestPanelTag() (string, error) {
	c := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, panelLatestRelURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "nd-cli/"+Version)
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub releases API returned status %d", resp.StatusCode)
	}
	var rel GitHubRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", err
	}
	tag := strings.TrimSpace(rel.TagName)
	if tag == "" {
		return "", errors.New("GitHub latest release returned empty tag_name")
	}
	return tag, nil
}

// RunPanel manages remote NextDeploy Panel version checks and self-updates.
func RunPanel(cl *client.Client, args []string) error {
	return runPanelWithOps(cl, args, defaultPanelOps())
}

func runPanelWithOps(cl *client.Client, args []string, ops *panelOps) error {
	if len(args) == 0 || HasHelpOption(args[:1]) {
		printPanelHelp(ops.stdout)
		return nil
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "version":
		return runPanelVersion(cl, rest, ops)
	case "status":
		return runPanelStatus(cl, rest, ops)
	case "update", "upgrade":
		return runPanelUpdate(cl, rest, ops)
	default:
		printPanelHelp(ops.stderr)
		return fmt.Errorf("unknown panel subcommand %q", sub)
	}
}

func printPanelHelp(w io.Writer) {
	fmt.Fprintln(w, "Usage: nd panel <version|status|update> [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  version [--json]           Show the running NextDeploy Panel version")
	fmt.Fprintln(w, "  status [--json]            Show panel update status and deployment mode")
	fmt.Fprintln(w, "  update [flags]             Update a Docker Compose NextDeploy Panel VPS")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Update flags:")
	fmt.Fprintln(w, "  --check                    Only check current vs target version")
	fmt.Fprintln(w, "  --version <vX.Y.Z|latest>  Target version tag (default: latest GitHub release)")
	fmt.Fprintln(w, "  --force                    Re-apply even if image ID matches")
	fmt.Fprintln(w, "  --yes, -y                  Skip confirmation prompt")
	fmt.Fprintln(w, "  --timeout <duration>       Wait timeout for update completion (default: 600s)")
	fmt.Fprintln(w, "  --no-wait                  Return immediately after launching updater helper")
	fmt.Fprintln(w, "  --json                     Output structured JSON")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Note: Panels older than v2.9.15 must be updated once via SSH: sudo nextdeploy-update")
}

func printLegacyPanelHint(w io.Writer) {
	fmt.Fprintln(w, "This panel is older than v2.9.15 and does not support remote self-update yet.")
	fmt.Fprintln(w, "Update it once over SSH:  sudo nextdeploy-update")
	fmt.Fprintln(w, "Note: nextdeploy-update resets the image tag to :latest; afterwards `nd panel update` works directly.")
}

func apiErrMessage(data []byte, code int) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &e) == nil && strings.TrimSpace(e.Error) != "" {
		return strings.TrimSpace(e.Error)
	}
	msg := strings.TrimSpace(string(data))
	if msg == "" {
		return fmt.Sprintf("HTTP %d", code)
	}
	return fmt.Sprintf("HTTP %d: %s", code, msg)
}

func runPanelVersion(cl *client.Client, args []string, ops *panelOps) error {
	jsonOut := false
	for _, a := range args {
		if a == "--json" || a == "-j" {
			jsonOut = true
		} else {
			return fmt.Errorf("unknown flag: %s", a)
		}
	}
	data, code, err := cl.Do("GET", "/api/v1/system/version", nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		printLegacyPanelHint(ops.stderr)
		return errors.New("panel endpoint /api/v1/system/version not found (panel < v2.9.15)")
	}
	if code != http.StatusOK {
		return fmt.Errorf("failed to get panel version: %s", apiErrMessage(data, code))
	}
	if jsonOut {
		fmt.Fprintln(ops.stdout, string(data))
		return nil
	}
	var res panelVersionResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return err
	}
	fmt.Fprintf(ops.stdout, "Panel version: %s\n", res.Version)
	if res.Mode != "" {
		fmt.Fprintf(ops.stdout, "Mode:          %s\n", res.Mode)
	}
	if res.ImageRef != "" {
		fmt.Fprintf(ops.stdout, "Image:         %s\n", res.ImageRef)
	}
	if res.InstallDir != "" {
		fmt.Fprintf(ops.stdout, "Install dir:   %s\n", res.InstallDir)
	}
	if res.ModeReason != "" {
		fmt.Fprintf(ops.stdout, "Note:          %s\n", res.ModeReason)
	}
	return nil
}

func runPanelStatus(cl *client.Client, args []string, ops *panelOps) error {
	jsonOut := false
	for _, a := range args {
		if a == "--json" || a == "-j" {
			jsonOut = true
		} else {
			return fmt.Errorf("unknown flag: %s", a)
		}
	}
	if err := requireAdminRole(cl, "nd panel status"); err != nil {
		return err
	}
	data, code, err := cl.Do("GET", "/api/v1/system/update/status", nil)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		printLegacyPanelHint(ops.stderr)
		return errors.New("panel endpoint /api/v1/system/update/status not found (panel < v2.9.15)")
	}
	if code != http.StatusOK {
		return fmt.Errorf("failed to get panel update status: %s", apiErrMessage(data, code))
	}
	if jsonOut {
		fmt.Fprintln(ops.stdout, string(data))
		return nil
	}
	var res panelUpdateStatusResponse
	if err := json.Unmarshal(data, &res); err != nil {
		return err
	}
	fmt.Fprintf(ops.stdout, "Panel version:   %s\n", res.Version)
	fmt.Fprintf(ops.stdout, "Updater running: %v\n", res.UpdaterRunning)
	fmt.Fprintf(ops.stdout, "Status:          %s\n", res.State.Status)
	if res.State.TargetVersion != "" || res.State.TargetRef != "" {
		fmt.Fprintf(ops.stdout, "Target:          %s (%s)\n", res.State.TargetVersion, res.State.TargetRef)
	}
	if res.State.Error != "" {
		fmt.Fprintf(ops.stdout, "Error:           %s\n", res.State.Error)
	}
	if res.State.DBRestored {
		fmt.Fprintf(ops.stdout, "DB restored:     yes\n")
	}
	return nil
}

func validateTargetVersionCLI(v string) error {
	if v == "latest" {
		return nil
	}
	m := rePanelTag.FindStringSubmatch(v)
	if m == nil {
		return fmt.Errorf("invalid --version %q: expected \"latest\" or \"vX.Y.Z\"", v)
	}
	maj, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	pat, _ := strconv.Atoi(m[3])
	if maj < 2 || (maj == 2 && (min < 9 || (min == 9 && pat < 15))) {
		return fmt.Errorf("version %s is below minimum automated target v2.9.15", v)
	}
	return nil
}

func runPanelUpdate(cl *client.Client, args []string, ops *panelOps) error {
	if HasHelpOption(args) {
		printPanelHelp(ops.stdout)
		return nil
	}
	var (
		target  string
		check   bool
		force   bool
		yes     bool
		noWait  bool
		jsonOut bool
		timeout = 600 * time.Second
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--check" || a == "-c":
			check = true
		case a == "--force" || a == "-f":
			force = true
		case a == "--yes" || a == "-y":
			yes = true
		case a == "--no-wait":
			noWait = true
		case a == "--json" || a == "-j":
			jsonOut = true
		case a == "--version" && i+1 < len(args):
			i++
			target = strings.TrimSpace(args[i])
		case strings.HasPrefix(a, "--version="):
			target = strings.TrimSpace(strings.TrimPrefix(a, "--version="))
		case a == "--timeout" && i+1 < len(args):
			i++
			d, err := time.ParseDuration(strings.TrimSpace(args[i]))
			if err != nil || d <= 0 {
				return fmt.Errorf("invalid --timeout %q", args[i])
			}
			timeout = d
		case strings.HasPrefix(a, "--timeout="):
			raw := strings.TrimSpace(strings.TrimPrefix(a, "--timeout="))
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return fmt.Errorf("invalid --timeout %q", raw)
			}
			timeout = d
		default:
			return fmt.Errorf("unknown flag: %s", a)
		}
	}

	if err := requireAdminRole(cl, "nd panel update"); err != nil {
		return err
	}

	verData, verCode, err := cl.Do("GET", "/api/v1/system/version", nil)
	if err != nil {
		return err
	}
	if verCode == http.StatusNotFound {
		printLegacyPanelHint(ops.stderr)
		return errors.New("panel does not support remote self-update yet (panel < v2.9.15)")
	}
	if verCode != http.StatusOK {
		return fmt.Errorf("failed to inspect panel version: %s", apiErrMessage(verData, verCode))
	}
	var cur panelVersionResponse
	if err := json.Unmarshal(verData, &cur); err != nil {
		return err
	}

	if target == "" {
		tag, ferr := ops.fetch()
		if ferr != nil {
			return fmt.Errorf("failed to resolve latest GitHub release (pass --version vX.Y.Z or --version latest): %w", ferr)
		}
		target = tag
	}
	if err := validateTargetVersionCLI(target); err != nil {
		return err
	}

	curClean := strings.TrimPrefix(cur.Version, "v")
	tgtClean := strings.TrimPrefix(target, "v")
	if check {
		upToDate := target != "latest" && cur.Version != "dev" && !strings.HasPrefix(cur.Version, "main-") && compareSemver(tgtClean, curClean) <= 0
		if jsonOut {
			out, _ := json.MarshalIndent(map[string]any{
				"current_version": cur.Version,
				"target_version":  target,
				"mode":            cur.Mode,
				"up_to_date":      upToDate,
			}, "", "  ")
			fmt.Fprintln(ops.stdout, string(out))
			return nil
		}
		if upToDate {
			fmt.Fprintf(ops.stdout, "Panel is already up to date (%s).\n", cur.Version)
		} else {
			fmt.Fprintf(ops.stdout, "Panel update available: %s -> %s (mode=%s)\n", cur.Version, target, cur.Mode)
		}
		return nil
	}

	if cur.Mode == "unsupported" {
		return fmt.Errorf("automated update unsupported on this panel: %s", cur.ModeReason)
	}

	if !yes && !jsonOut && stdinIsTerminal(ops.stdin) {
		fmt.Fprintf(ops.stdout, "Update panel %s (%s -> %s)? The panel will restart briefly.\nType 'yes' to continue: ", cl.ServerURL(), cur.Version, target)
		line, _ := bufio.NewReader(ops.stdin).ReadString('\n')
		if !strings.EqualFold(strings.TrimSpace(line), "yes") && !strings.EqualFold(strings.TrimSpace(line), "y") {
			return errors.New("aborted: nothing was changed")
		}
	}

	if !jsonOut {
		ui.Step("Requesting panel update %s -> %s (pull, smoke test, DB backup)...", cur.Version, target)
	}
	payload := map[string]any{
		"version": target,
		"force":   force,
	}
	data, code, err := cl.DoWithTimeout("POST", "/api/v1/system/update", payload, 3*time.Minute)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		printLegacyPanelHint(ops.stderr)
		return errors.New("panel does not support remote self-update yet (panel < v2.9.15)")
	}
	if code != http.StatusOK && code != http.StatusAccepted {
		return fmt.Errorf("panel update rejected: %s", apiErrMessage(data, code))
	}

	var st panelUpdateStateView
	if err := json.Unmarshal(data, &st); err != nil {
		return err
	}
	if code == http.StatusOK || st.Status == "already_current" {
		if jsonOut {
			fmt.Fprintln(ops.stdout, string(data))
			return nil
		}
		ui.Success("Panel is already current (%s)", cur.Version)
		return nil
	}
	if noWait {
		if jsonOut {
			fmt.Fprintln(ops.stdout, string(data))
			return nil
		}
		ui.Success("Panel update started in background (%s -> %s). Run 'nd panel status' to monitor.", cur.Version, st.TargetVersion)
		return nil
	}

	deadline := ops.now().Add(timeout)
	for ops.now().Before(deadline) {
		ops.sleep(3 * time.Second)
		sData, sCode, sErr := cl.DoWithTimeout("GET", "/api/v1/system/update/status?wait_seconds=5", nil, 15*time.Second)
		if sErr != nil || sCode >= 500 || sCode == http.StatusBadGateway || sCode == http.StatusServiceUnavailable {
			// Panel container is restarting; retry until timeout.
			continue
		}
		if sCode != http.StatusOK {
			continue
		}
		var status panelUpdateStatusResponse
		if json.Unmarshal(sData, &status) != nil {
			continue
		}
		if status.State.Status == "starting" || status.UpdaterRunning {
			continue
		}
		if jsonOut {
			fmt.Fprintln(ops.stdout, string(sData))
		}
		switch status.State.Status {
		case "succeeded":
			if !jsonOut {
				ui.Success("Panel updated successfully: %s -> %s", status.State.FromVersion, status.Version)
			}
			return nil
		case "rolled_back":
			return fmt.Errorf("panel update failed and rolled back to %s: %s (db_restored=%v)", status.Version, status.State.Error, status.State.DBRestored)
		case "rollback_failed":
			return fmt.Errorf("panel update AND automatic rollback failed: %s", status.State.Error)
		case "failed":
			return fmt.Errorf("panel update failed: %s", status.State.Error)
		}
	}
	return fmt.Errorf("timed out after %s waiting for panel update to finish; check 'nd panel status'", timeout)
}
