package cmd

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"nd/internal/client"
	"nd/internal/config"
	"nd/internal/ui"
)

// RunBackup handles all backup operations under 'nd backup' or 'nd backups'.
func RunBackup(cl *client.Client, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		printBackupHelp()
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list", "ls", "history":
		return runBackupList(cl, rest)
	case "create", "manual", "run":
		return runBackupCreate(cl, rest)
	case "log":
		return runBackupLog(cl, rest)
	case "restore":
		return runBackupRestore(cl, rest)
	case "schedule", "schedules":
		return runBackupSchedule(cl, rest)
	case "dest", "destination", "destinations":
		return runBackupDestList(cl, rest)
	default:
		return fmt.Errorf("unknown backup command %q. Run 'nd backup --help' for usage", sub)
	}
}

func printBackupHelp() {
	fmt.Println("Usage: nd backup <command> [args...]")
	fmt.Println("\nManage application backups, schedules, and remote cloud destinations:")
	fmt.Println("  list [app_id] [--all]                         List backup history")
	fmt.Println("  create [app_id] [dest_id] [--type app|volume|full] [--volumes v1,v2] [--pause]  Trigger manual backup")
	fmt.Println("  log [app_id] <history_id>                     View execution log of a backup")
	fmt.Println("  restore [app_id] <history_id>                 Restore app from backup history")
	fmt.Println("  schedule <list|add|rm>                        Manage automated backup schedules")
	fmt.Println("  dest list                                     List connected cloud backup destinations")
}

func runBackupList(cl *client.Client, args []string) error {
	if hasHelpFlag(args) {
		fmt.Println("Usage: nd backup list [app_id] [--all] [--json]")
		return nil
	}
	allApps := false
	var clean []string
	for _, a := range args {
		if a == "--all" {
			allApps = true
		} else {
			clean = append(clean, a)
		}
	}
	jsonOut, rem := extractJSONFlag(clean)
	urlPath := "/api/v1/backups/history"
	if !allApps {
		if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
			appID, _, _ := resolveAppID(rem)
			if appID != "" {
				urlPath += "?app_id=" + url.QueryEscape(appID)
			}
		} else if pc, err := config.LoadProject("."); err == nil && pc.AppID != "" {
			urlPath += "?app_id=" + url.QueryEscape(pc.AppID)
		}
	}

	data, status, err := cl.Do("GET", urlPath, nil)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("error: %s", client.JSONError(data))
	}

	if jsonOut {
		fmt.Println(strings.TrimSpace(string(data)))
		return nil
	}
	history := decodeBackupHistory(data)
	if len(history) == 0 {
		fmt.Println("No backup history found.")
		return nil
	}

	fmt.Printf("%-6s %-26s %-8s %-10s %-12s %-20s\n", "ID", "APP ID", "DEST ID", "STATUS", "SIZE", "DATE")
	fmt.Println(strings.Repeat("─", 88))
	for _, h := range history {
		sizeStr := formatFileSize(h.Size)
		dateStr := h.CreatedAt
		if len(dateStr) > 19 {
			dateStr = dateStr[:19]
		}
		fmt.Printf("%-6d %-26s %-8d %-10s %-12s %-20s\n", h.ID, h.AppID, h.DestID, h.Status, sizeStr, dateStr)
		if h.Status == "failed" && h.Error != "" {
			fmt.Printf("       ↳ %s\n", truncateRunes(h.Error, 160))
		}
	}
	return nil
}

type backupHistoryRow struct {
	ID        int64
	AppID     string
	DestID    int64
	Status    string
	Size      int64
	CreatedAt string
	Error     string
}

type backupScheduleRow struct {
	ID              int64
	AppID           string
	DestID          int64
	BackupType      string
	VolumeNames     string
	CronExpr        string
	RetentionCount  int
	Enabled         bool
	PauseContainers bool
}

// decodeBackupHistory reads the backup history list. Older panels sent the raw database rows
// (AppID, SizeBytes, ...), newer ones snake_case keys; both are accepted.
func decodeBackupHistory(data []byte) []backupHistoryRow {
	var raw []map[string]any
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	pick := func(m map[string]any, keys ...string) any {
		for _, k := range keys {
			if v, ok := m[k]; ok && v != nil {
				return v
			}
		}
		return nil
	}
	str := func(v any) string { s, _ := v.(string); return s }
	num := func(v any) int64 { f, _ := v.(float64); return int64(f) }
	out := make([]backupHistoryRow, 0, len(raw))
	for _, m := range raw {
		out = append(out, backupHistoryRow{
			ID:        num(pick(m, "id", "ID")),
			AppID:     str(pick(m, "app_id", "AppID")),
			DestID:    num(pick(m, "destination_id", "DestinationID")),
			Status:    str(pick(m, "status", "Status")),
			Size:      num(pick(m, "size_bytes", "SizeBytes")),
			CreatedAt: str(pick(m, "created_at", "CreatedAt")),
			Error:     str(pick(m, "error_message", "ErrorMessage")),
		})
	}
	return out
}

// decodeBackupSchedules reads the backup schedules list, supporting both snake_case JSON DTOs
// and legacy raw Go struct PascalCase fields.
func decodeBackupSchedules(data []byte) []backupScheduleRow {
	var raw []map[string]any
	if json.Unmarshal(data, &raw) != nil {
		var wrapped struct {
			Schedules []map[string]any `json:"schedules"`
		}
		if json.Unmarshal(data, &wrapped) == nil {
			raw = wrapped.Schedules
		}
	}
	if len(raw) == 0 {
		return nil
	}
	pick := func(m map[string]any, keys ...string) any {
		for _, k := range keys {
			if v, ok := m[k]; ok && v != nil {
				return v
			}
		}
		return nil
	}
	str := func(v any) string { s, _ := v.(string); return s }
	num := func(v any) int64 { f, _ := v.(float64); return int64(f) }
	boolVal := func(v any, def bool) bool {
		if b, ok := v.(bool); ok {
			return b
		}
		return def
	}
	out := make([]backupScheduleRow, 0, len(raw))
	for _, m := range raw {
		ret := int(num(pick(m, "retention_count", "keep_count", "retention", "RetentionCount", "KeepCount")))
		bType := str(pick(m, "backup_type", "BackupType", "type"))
		if bType == "" {
			bType = "app"
		}
		out = append(out, backupScheduleRow{
			ID:              num(pick(m, "id", "ID")),
			AppID:           str(pick(m, "app_id", "AppID")),
			DestID:          num(pick(m, "destination_id", "dest_id", "DestinationID")),
			BackupType:      bType,
			VolumeNames:     str(pick(m, "volume_names", "VolumeNames")),
			CronExpr:        str(pick(m, "cron_expression", "CronExpression", "cron")),
			RetentionCount:  ret,
			Enabled:         boolVal(pick(m, "enabled", "Enabled"), false),
			PauseContainers: boolVal(pick(m, "pause_containers", "PauseContainers"), false),
		})
	}
	return out
}

func truncateRunes(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func runBackupCreate(cl *client.Client, args []string) error {
	if hasHelpFlag(args) {
		fmt.Println("Usage: nd backup create [app_id] [dest_id] [--type app|volume|full] [--volumes v1,v2] [--pause]")
		return nil
	}

	destID := int64(0)
	backupType := "app"
	volumeNames := ""
	pauseContainers := false
	var restForApp []string

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case (a == "-t" || a == "--type") && i+1 < len(args):
			backupType = args[i+1]
			i++
		case strings.HasPrefix(a, "--type="):
			backupType = strings.TrimPrefix(a, "--type=")
		case a == "--volumes" && i+1 < len(args):
			volumeNames = args[i+1]
			i++
		case strings.HasPrefix(a, "--volumes="):
			volumeNames = strings.TrimPrefix(a, "--volumes=")
		case a == "--pause":
			pauseContainers = true
		default:
			restForApp = append(restForApp, a)
		}
	}

	appID, rem, err := resolveAppID(restForApp)
	if err != nil {
		return err
	}

	for i := 0; i < len(rem); i++ {
		if id, perr := strconv.ParseInt(rem[i], 10, 64); perr == nil && destID == 0 {
			destID = id
		}
	}

	payload := map[string]interface{}{
		"app_id":      appID,
		"dest_id":     destID,
		"type":        backupType,
		"backup_type": backupType,
	}
	if volumeNames != "" {
		payload["volume_names"] = volumeNames
	}
	if pauseContainers {
		payload["pause_containers"] = true
	}

	fmt.Printf("→ Triggering %s backup for %s...\n", backupType, appID)
	data, status, err := cl.Do("POST", "/api/v1/backups/manual", payload)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("backup failed: %s", client.JSONError(data))
	}
	ui.Success("Backup started for app %s", appID)
	return nil
}

func runBackupLog(cl *client.Client, args []string) error {
	if hasHelpFlag(args) {
		fmt.Println("Usage: nd backup log [app_id] <history_id>")
		return nil
	}
	appID, rem, err := resolveAppID(args)
	histID := ""
	if len(rem) > 0 {
		histID = rem[0]
	} else if appID != "" {
		histID = appID
	}
	if err != nil || histID == "" {
		return fmt.Errorf("history ID required: nd backup log [app_id] <history_id>")
	}

	data, status, err := cl.Do("GET", "/api/v1/backups/history/"+url.PathEscape(histID)+"/log", nil)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("error: %s", client.JSONError(data))
	}
	var resp struct {
		Log string `json:"log"`
	}
	if err := json.Unmarshal(data, &resp); err == nil && resp.Log != "" {
		fmt.Println(resp.Log)
	} else {
		fmt.Println(string(data))
	}
	return nil
}

func runBackupRestore(cl *client.Client, args []string) error {
	if hasHelpFlag(args) {
		fmt.Println("Usage: nd backup restore [app_id] <history_id>")
		return nil
	}
	var appFlag string
	var posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (a == "-a" || a == "--app") && i+1 < len(args) {
			appFlag = args[i+1]
			i++
		} else if strings.HasPrefix(a, "--app=") {
			appFlag = strings.TrimPrefix(a, "--app=")
		} else if strings.HasPrefix(a, "-a=") {
			appFlag = strings.TrimPrefix(a, "-a=")
		} else {
			posArgs = append(posArgs, a)
		}
	}

	var appID, histID string
	pc, pcErr := config.LoadProject(".")
	hasLinked := pcErr == nil && pc.AppID != ""

	if appFlag != "" {
		appID = appFlag
		if len(posArgs) > 0 {
			histID = posArgs[0]
		}
	} else if hasLinked {
		if len(posArgs) == 1 {
			appID = pc.AppID
			histID = posArgs[0]
		} else if len(posArgs) >= 2 {
			appID = posArgs[0]
			histID = posArgs[1]
		}
	} else {
		if len(posArgs) >= 2 {
			appID = posArgs[0]
			histID = posArgs[1]
		}
	}

	if appID == "" || histID == "" {
		return fmt.Errorf("history ID required: nd backup restore [app_id] <history_id>")
	}

	fmt.Printf("→ Restoring app %s from backup #%s...\n", appID, histID)
	data, status, err := cl.Do("POST", "/api/v1/backups/restore/"+url.PathEscape(histID), nil)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("restore failed: %s", client.JSONError(data))
	}
	ui.Success("Restore started for app %s from backup #%s", appID, histID)
	return nil
}

func runBackupSchedule(cl *client.Client, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("Usage: nd backup schedule <list|add|rm> [args...]")
		fmt.Println("\nCommands:")
		fmt.Println("  list [app_id] [--all] [--json]                              List backup schedules")
		fmt.Println("  add [app_id] <dest_id> \"<cron>\" [--retention 7] [--type app|volume|full] [--volumes v1] [--pause]  Create schedule")
		fmt.Println("  rm [app_id] <schedule_id>                                   Delete backup schedule")
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list", "ls":
		if hasHelpFlag(rest) {
			fmt.Println("Usage: nd backup schedule list [app_id] [--all] [--json]")
			return nil
		}
		allApps := false
		var clean []string
		for _, a := range rest {
			if a == "--all" {
				allApps = true
			} else {
				clean = append(clean, a)
			}
		}
		jsonOut, rem := extractJSONFlag(clean)
		appID := ""
		if !allApps {
			if len(rem) > 0 && !strings.HasPrefix(rem[0], "-") {
				appID, _, _ = resolveAppID(rem)
			} else if pc, err := config.LoadProject("."); err == nil && pc.AppID != "" {
				appID = pc.AppID
			}
		}
		urlPath := "/api/v1/backups/schedules"
		if appID != "" {
			urlPath += "?app_id=" + url.QueryEscape(appID)
		}
		data, status, err := cl.Do("GET", urlPath, nil)
		if err != nil {
			return err
		}
		if status >= 400 {
			return fmt.Errorf("error: %s", client.JSONError(data))
		}
		if jsonOut {
			fmt.Println(strings.TrimSpace(string(data)))
			return nil
		}
		schedules := decodeBackupSchedules(data)
		if len(schedules) == 0 {
			fmt.Println("No backup schedules configured.")
			return nil
		}
		fmt.Printf("%-6s %-26s %-8s %-8s %-16s %-10s %-8s\n", "ID", "APP ID", "DEST ID", "TYPE", "SCHEDULE", "RETENTION", "ENABLED")
		fmt.Println(strings.Repeat("─", 88))
		for _, s := range schedules {
			enStr := "yes"
			if !s.Enabled {
				enStr = "no"
			}
			fmt.Printf("%-6d %-26s %-8d %-8s %-16s %-10d %-8s\n", s.ID, s.AppID, s.DestID, s.BackupType, s.CronExpr, s.RetentionCount, enStr)
		}
		return nil

	case "add":
		if hasHelpFlag(rest) {
			fmt.Println("Usage: nd backup schedule add [app_id] <dest_id> \"<cron>\" [--retention 7] [--type app|volume|full] [--volumes v1] [--pause]")
			return nil
		}
		var appFlag string
		backupType := "app"
		volumeNames := ""
		pauseContainers := false
		retention := 7
		var posArgs []string

		for i := 0; i < len(rest); i++ {
			a := rest[i]
			switch {
			case (a == "-a" || a == "--app") && i+1 < len(rest):
				appFlag = rest[i+1]
				i++
			case strings.HasPrefix(a, "--app="):
				appFlag = strings.TrimPrefix(a, "--app=")
			case strings.HasPrefix(a, "-a="):
				appFlag = strings.TrimPrefix(a, "-a=")
			case a == "--retention" && i+1 < len(rest):
				if n, rerr := strconv.Atoi(rest[i+1]); rerr == nil && n >= 1 {
					retention = n
				}
				i++
			case strings.HasPrefix(a, "--retention="):
				if n, rerr := strconv.Atoi(strings.TrimPrefix(a, "--retention=")); rerr == nil && n >= 1 {
					retention = n
				}
			case (a == "-t" || a == "--type") && i+1 < len(rest):
				backupType = rest[i+1]
				i++
			case strings.HasPrefix(a, "--type="):
				backupType = strings.TrimPrefix(a, "--type=")
			case a == "--volumes" && i+1 < len(rest):
				volumeNames = rest[i+1]
				i++
			case strings.HasPrefix(a, "--volumes="):
				volumeNames = strings.TrimPrefix(a, "--volumes=")
			case a == "--pause":
				pauseContainers = true
			default:
				posArgs = append(posArgs, a)
			}
		}

		pc, pcErr := config.LoadProject(".")
		hasLinked := pcErr == nil && pc.AppID != ""

		var appID string
		var rem []string

		if appFlag != "" {
			appID = appFlag
			rem = posArgs
		} else if hasLinked {
			if len(posArgs) >= 3 {
				appID = posArgs[0]
				rem = posArgs[1:]
			} else if len(posArgs) == 2 {
				appID = pc.AppID
				rem = posArgs
			}
		} else {
			if len(posArgs) >= 3 {
				appID = posArgs[0]
				rem = posArgs[1:]
			}
		}

		if appID == "" || len(rem) < 2 {
			return fmt.Errorf("usage: nd backup schedule add [app_id] <dest_id> \"<cron>\" [--retention 7]")
		}
		destID, _ := strconv.ParseInt(rem[0], 10, 64)
		cronExpr := rem[1]

		payload := map[string]interface{}{
			"app_id":      appID,
			"dest_id":     destID,
			"cron":        cronExpr,
			"retention":   retention,
			"type":        backupType,
			"backup_type": backupType,
		}
		if volumeNames != "" {
			payload["volume_names"] = volumeNames
		}
		if pauseContainers {
			payload["pause_containers"] = true
		}
		data, status, err := cl.Do("POST", "/api/v1/backups/schedules", payload)
		if err != nil {
			return err
		}
		if status >= 400 {
			return fmt.Errorf("failed to create schedule: %s", client.JSONError(data))
		}
		ui.Success("Created backup schedule (%s) for app %s", cronExpr, appID)
		return nil

	case "rm", "delete":
		if hasHelpFlag(rest) {
			fmt.Println("Usage: nd backup schedule rm [app_id] <schedule_id>")
			return nil
		}
		schedID := ""
		if len(rest) == 1 {
			schedID = rest[0]
		} else if len(rest) >= 2 {
			schedID = rest[1]
		}
		if schedID == "" {
			return fmt.Errorf("schedule ID required: nd backup schedule rm [app_id] <schedule_id>")
		}
		data, status, err := cl.Do("DELETE", "/api/v1/backups/schedules/"+url.PathEscape(schedID), nil)
		if err != nil {
			return err
		}
		if status >= 400 {
			return fmt.Errorf("failed to delete schedule: %s", client.JSONError(data))
		}
		ui.Success("Deleted backup schedule #%s", schedID)
		return nil
	}
	return fmt.Errorf("unknown schedule command %q", sub)
}

func runBackupDestList(cl *client.Client, args []string) error {
	if hasHelpFlag(args) {
		fmt.Println("Usage: nd backup dest list [--json]")
		return nil
	}
	data, status, err := cl.Do("GET", "/api/v1/backups/destinations", nil)
	if err != nil {
		return err
	}
	if status >= 400 {
		return fmt.Errorf("error: %s", client.JSONError(data))
	}

	jsonOut, _ := extractJSONFlag(args)
	if jsonOut {
		fmt.Println(strings.TrimSpace(string(data)))
		return nil
	}
	type destRow struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		Provider string `json:"provider"`
	}
	// The panel answers {"destinations": [...]}; a bare list is accepted too.
	var dests []destRow
	var wrapped struct {
		Destinations []destRow `json:"destinations"`
	}
	if json.Unmarshal(data, &wrapped) == nil && wrapped.Destinations != nil {
		dests = wrapped.Destinations
	} else {
		_ = json.Unmarshal(data, &dests)
	}
	if len(dests) == 0 {
		fmt.Println("No backup destinations configured. Configure Google Drive or S3/R2 in NextDeploy Panel (/backup).")
		return nil
	}

	fmt.Printf("%-6s %-24s %-12s\n", "ID", "DESTINATION NAME", "PROVIDER")
	fmt.Println(strings.Repeat("─", 45))
	for _, d := range dests {
		fmt.Printf("%-6d %-24s %-12s\n", d.ID, d.Name, d.Provider)
	}
	return nil
}
