// nd — NextDeploy CLI
// Usage: nd <command> [args]
package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"time"

	"nd/cmd"
	"nd/internal/client"
	"nd/internal/config"
)

// version is set at build time via -ldflags "-X main.version=1.2.3"
var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	if version != "" && version != "dev" {
		cmd.Version = version
	} else {
		version = cmd.Version
	}
	rawArgs := os.Args[1:]
	if len(rawArgs) == 0 {
		cmd.PrintHelp()
		return 0
	}

	// Extract global flags like -a / --app and -A / --account before command dispatch
	var globalApp string
	var globalAccount string
	var args []string
	for i := 0; i < len(rawArgs); i++ {
		a := rawArgs[i]
		if (a == "-a" || a == "--app") && i+1 < len(rawArgs) {
			globalApp = rawArgs[i+1]
			i++
		} else if strings.HasPrefix(a, "--app=") {
			globalApp = strings.TrimPrefix(a, "--app=")
		} else if strings.HasPrefix(a, "-a=") {
			globalApp = strings.TrimPrefix(a, "-a=")
		} else if (a == "-A" || a == "--account") && i+1 < len(rawArgs) {
			globalAccount = rawArgs[i+1]
			i++
		} else if strings.HasPrefix(a, "--account=") {
			globalAccount = strings.TrimPrefix(a, "--account=")
		} else if strings.HasPrefix(a, "-A=") {
			globalAccount = strings.TrimPrefix(a, "-A=")
		} else {
			args = append(args, a)
		}
	}

	if globalAccount != "" {
		_ = os.Setenv("ND_ACCOUNT", globalAccount)
	}

	if len(args) == 0 {
		cmd.PrintHelp()
		return 0
	}

	command := args[0]
	rest := args[1:]
	if globalApp != "" {
		rest = append(rest, "--app", globalApp)
	}

	// Commands that don't need auth or handle config locally
	switch command {
	case "account", "accounts":
		if err := cmd.RunAccount(rest); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		return 0
	case "login":
		if err := cmd.RunLogin(rest); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		return 0
	case "logout":
		if err := cmd.RunLogout(rest); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		return 0
	case "version", "--version", "-v":
		fmt.Printf("nd version %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		return 0
	case "update":
		if err := cmd.RunUpdate(rest); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		return 0
	case "completion":
		cmd.RunCompletion(rest)
		return 0
	case "edge":
		if err := cmd.RunEdge(rest); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return 1
		}
		return 0
	case "help", "--help", "-h":
		section := ""
		if len(rest) > 0 {
			section = strings.ToLower(strings.TrimSpace(rest[0]))
		}
		cmd.PrintHelpSection(section)
		return 0
	case "--help-user":
		cmd.PrintHelpSection("user")
		return 0
	case "--help-admin":
		cmd.PrintHelpSection("admin")
		return 0
	}

	offlineHelp := cmd.IsOfflineHelp(command, rest)
	var cfg config.Config
	var cl *client.Client
	if !offlineHelp {
		// All other commands require a saved config or env variables
		var err error
		cfg, err = config.Load()
		if err != nil || cfg.ServerURL == "" || cfg.Token == "" {
			fmt.Fprintln(os.Stderr, "Not logged in. Run: nd login <server_url> or set ND_SERVER_URL and ND_TOKEN")
			return 1
		}

		// Ensure persistent device session ID
		sessID := cfg.EnsureDeviceID()
		if cfg.DeviceID != "" {
			_ = config.Save(cfg)
		}
		cl = client.New(cfg, sessID, version)

		// Register/refresh CLI session heartbeat for this device
		hostname, _ := os.Hostname()
		cl.Heartbeat(hostname, runtime.GOOS, runtime.GOARCH, version)
		go heartbeatLoop(cl, hostname, version)
	}

	var err error

	// Handle graceful termination on Ctrl+C (SIGINT)
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt)
	go func() {
		<-sigChan
		os.Exit(130)
	}()

	switch command {
	case "whoami":
		err = cmd.RunWhoami(cl, cfg, rest)
	case "quota":
		err = cmd.RunQuota(cl, rest)
	case "users":
		err = cmd.RunUsers(cl, rest)
	case "apps", "list":
		err = cmd.RunApps(cl, rest)
	case "create", "new":
		err = cmd.RunCreate(cl, rest)
	case "delete", "destroy", "rm":
		err = cmd.RunDelete(cl, rest)
	case "ps", "processes":
		err = cmd.RunPS(cl, rest)
	case "containers":
		err = cmd.RunContainers(cl, rest)
	case "images":
		err = cmd.RunImages(cl, rest)
	case "info", "status":
		err = cmd.RunStatus(cl, rest)
	case "open":
		err = cmd.RunOpen(cl, rest)
	case "link":
		err = cmd.RunLink(cl, rest)
	case "unlink":
		err = cmd.RunUnlink(cl, rest)
	case "git":
		err = cmd.RunGit(cl, rest)
	case "push":
		err = cmd.RunPush(cl, rest)
	case "pull":
		err = cmd.RunPull(cl, rest)
	case "diff":
		err = cmd.RunDiff(cl, rest)
	case "deploy", "redeploy":
		err = cmd.RunDeploy(cl, rest)
	case "stop":
		err = cmd.RunStop(cl, rest)
	case "down":
		err = cmd.RunDown(cl, rest)
	case "restart":
		err = cmd.RunRestart(cl, rest)
	case "logs":
		err = cmd.RunLogs(cl, rest)
	case "exec", "run":
		err = cmd.RunExec(cl, rest)
	case "shell":
		err = cmd.RunShell(cl, rest)
	case "server-exec":
		err = cmd.RunServerExec(cl, rest)
	case "server-shell":
		err = cmd.RunServerShell(cl, rest)
	case "panel":
		err = cmd.RunPanel(cl, rest)
	case "php":
		err = cmd.RunPHP(cl, rest)
	case "db":
		err = cmd.RunDB(cl, rest)
	case "volume", "volumes":
		err = cmd.RunVolume(cl, rest)
	case "backup", "backups":
		err = cmd.RunBackup(cl, rest)
	case "proxy":
		err = cmd.RunProxy(cl, rest)
	case "ai":
		err = cmd.RunAI(cl, rest)
	case "shield":
		err = cmd.RunShield(cl, rest)
	case "top", "stats":
		err = cmd.RunTop(cl, rest)
	case "clean":
		err = cmd.RunClean(cl, rest)
	case "audit":
		err = cmd.RunAudit(cl, rest)
	case "env":
		err = cmd.RunEnv(cl, rest)
	case "domain", "domains":
		err = cmd.RunDomain(cl, rest)
	case "files", "file", "ls":
		err = cmd.RunFiles(cl, rest)
	case "cat":
		err = cmd.RunFileRead(cl, rest)
	case "edit":
		err = cmd.RunFileEdit(cl, rest)
	case "folder":
		err = cmd.RunFolder(cl, rest)
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", command)
		cmd.PrintHelp()
		return 1
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// heartbeatLoop sends a heartbeat every 2 minutes while the CLI is running.
func heartbeatLoop(cl *client.Client, hostname, ver string) {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		cl.Heartbeat(hostname, runtime.GOOS, runtime.GOARCH, ver)
	}
}
