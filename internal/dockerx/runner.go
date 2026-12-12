package dockerx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"panel/internal/dockerapi"
	"panel/internal/perflog"
	"panel/internal/runutil"
)

type Result = runutil.Result

type ComposePsRow struct {
	Name    string `json:"Name"`
	Service string `json:"Service"`
	State   string `json:"State"`
	Status  string `json:"Status"`
	Image   string `json:"Image,omitempty"`
	Ports   string `json:"Ports,omitempty"`
	// WorkingDir is com.docker.compose.project.working_dir (SDK path only; empty from CLI fallback).
	WorkingDir string `json:"-"`
}

func run(ctx context.Context, dir string, args ...string) runutil.Result {
	return runutil.Run(ctx, dir, nil, args...)
}

// runCompose runs docker compose; envFiles are repeated --env-file (later overrides earlier).
func runCompose(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string, rest ...string) Result {
	args := composeBin(projectDir, composeFiles, project, envFiles, rest...)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = projectDir
	env := os.Environ()
	if os.Getenv("DOCKER_API_VERSION") == "" {
		env = append(env, "DOCKER_API_VERSION=1.44")
	}
	if configDir, ok := ctx.Value("docker_config").(string); ok && configDir != "" {
		env = append(env, "DOCKER_CONFIG="+configDir)
	}
	cmd.Env = env
	var buf bytes.Buffer
	out := io.Writer(&buf)
	if logW != nil {
		out = io.MultiWriter(&buf, logW)
	}
	cmd.Stdout = out
	cmd.Stderr = out
	err := cmd.Run()
	output := strings.TrimSpace(buf.String())
	if err != nil {
		if output == "" {
			output = err.Error()
		}
		return Result{OK: false, Output: output}
	}
	return Result{OK: true, Output: output}
}

func composeFileArg(projectDir, composeFile string) string {
	cleanDir := filepath.Clean(projectDir)
	cleanFile := filepath.Clean(composeFile)
	rel, err := filepath.Rel(cleanDir, cleanFile)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		rel = filepath.Base(composeFile)
	}
	return filepath.ToSlash(rel)
}

func composeBin(projectDir string, composeFiles []string, projectName string, envFiles []string, rest ...string) []string {
	pd := filepath.Clean(projectDir)
	a := []string{
		"docker", "compose",
		"--project-directory", pd,
		"-p", projectName,
	}
	for _, ef := range envFiles {
		ef = strings.TrimSpace(ef)
		if ef == "" {
			continue
		}
		a = append(a, "--env-file", ef)
	}
	for _, composeFile := range composeFiles {
		if strings.TrimSpace(composeFile) == "" {
			continue
		}
		a = append(a, "-f", composeFileArg(projectDir, composeFile))
	}
	return append(a, rest...)
}

func fixLineEndings(projectDir string) {
	matches, err := filepath.Glob(filepath.Join(projectDir, "*.sh"))
	if err != nil {
		return
	}
	for _, f := range matches {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		fixed := bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		if bytes.Equal(data, fixed) {
			continue
		}
		mode := os.FileMode(0o644)
		if st, err := os.Stat(f); err == nil {
			mode = st.Mode()
		}
		_ = os.WriteFile(f, fixed, mode)
	}
}

func ComposeUp(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	fixLineEndings(projectDir)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "up", "-d", "--build")
}

// ComposeBuild builds the images of a compose project without starting anything.
func ComposeBuild(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	fixLineEndings(projectDir)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "build")
}

// ComposeUpNoBuild starts existing containers/images without re-building from workspace source files.
func ComposeUpNoBuild(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	fixLineEndings(projectDir)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "up", "-d", "--no-build")
}

func ComposeApply(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	return ComposeApplyServices(ctx, projectDir, composeFiles, project, logW, envFiles)
}

func ComposeApplyServices(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string, services ...string) Result {
	fixLineEndings(projectDir)
	args := append([]string{"up", "-d"}, services...)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, args...)
}

// ComposeRmServices stops and removes specific service containers so their volumes are released.
func ComposeRmServices(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string, services ...string) Result {
	fixLineEndings(projectDir)
	args := append([]string{"rm", "-f", "-s"}, services...)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, args...)
}

func ComposeDown(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "down")
}

// ComposeDownDeleteProject runs compose down with volumes, orphans, and removes all service images for this project (--rmi all).
func ComposeDownDeleteProject(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "down", "--volumes", "--remove-orphans", "--rmi", "all")
}

func ComposeRestart(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "restart")
}

// ComposeRecreate recreates containers with new configuration or images (--force-recreate).
func ComposeRecreate(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string, services ...string) Result {
	fixLineEndings(projectDir)
	args := append([]string{"up", "-d", "--force-recreate"}, services...)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, args...)
}

// ComposePull pulls latest registry images for services without rebuilding local Dockerfiles.
func ComposePull(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	fixLineEndings(projectDir)
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "pull", "--ignore-buildable")
}

// ComposePullUp pulls latest images then brings the stack up (redeploy without rebuild).
func ComposePullUp(ctx context.Context, projectDir string, composeFiles []string, project string, logW io.Writer, envFiles []string) Result {
	fixLineEndings(projectDir)
	pull := runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "pull")
	if !pull.OK {
		return pull
	}
	return runCompose(ctx, projectDir, composeFiles, project, logW, envFiles, "up", "-d", "--build")
}

func ComposeLogs(ctx context.Context, projectDir string, composeFiles []string, project string, tail int, envFiles []string) Result {
	if tail <= 0 {
		tail = 80
	}
	return run(ctx, projectDir, composeBin(projectDir, composeFiles, project, envFiles, "logs", "--no-color", "--tail", fmt.Sprintf("%d", tail))...)
}

func ComposePS(ctx context.Context, projectDir string, composeFiles []string, project string, envFiles []string) ([]ComposePsRow, Result) {
	project = strings.TrimSpace(project)
	psStart := time.Now()
	if project != "" {
		sdkRows, err := dockerapi.ComposePS(ctx, project)
		if err == nil {
			rows := make([]ComposePsRow, 0, len(sdkRows))
			for _, sr := range sdkRows {
				rows = append(rows, ComposePsRow{
					Name:       sr.Name,
					Service:    sr.Service,
					State:      sr.State,
					Status:     sr.Status,
					Image:      sr.Image,
					Ports:      sr.Ports,
					WorkingDir: sr.WorkingDir,
				})
			}
			perflog.ComposePS(project, "sdk", time.Since(psStart), len(rows), true, "")
			return rows, Result{OK: true, Output: ""}
		}
		perflog.ComposePS(project, "sdk", time.Since(psStart), 0, false, err.Error())
		psStart = time.Now()
	}

	r := run(ctx, projectDir, composeBin(projectDir, composeFiles, project, envFiles, "ps", "-a", "--format", "json")...)
	if !r.OK {
		perflog.ComposePS(project, "cli", time.Since(psStart), 0, false, strings.TrimSpace(r.Output))
		return nil, r
	}
	trimmed := strings.TrimSpace(r.Output)
	if strings.HasPrefix(trimmed, "[") {
		var batch []ComposePsRow
		if err := json.Unmarshal([]byte(trimmed), &batch); err == nil {
			perflog.ComposePS(project, "cli", time.Since(psStart), len(batch), true, "")
			return batch, Result{OK: true, Output: ""}
		}
	}
	var rows []ComposePsRow
	sc := bufio.NewScanner(strings.NewReader(r.Output))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var row ComposePsRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		if row.Name != "" {
			rows = append(rows, row)
		}
	}
	perflog.ComposePS(project, "cli", time.Since(psStart), len(rows), true, "")
	return rows, Result{OK: true, Output: ""}
}

func ContainerRestart(ctx context.Context, name string) Result {
	name = strings.TrimSpace(name)
	if name == "" {
		return Result{OK: false, Output: "no container name"}
	}
	if err := dockerapi.RestartContainerByName(ctx, name); err == nil {
		return Result{OK: true, Output: ""}
	}
	return run(ctx, ".", "docker", "restart", name)
}

// ContainerStart runs `docker start` for an existing stopped container.
func ContainerStart(ctx context.Context, name string) Result {
	name = strings.TrimSpace(name)
	if name == "" {
		return Result{OK: false, Output: "no container name"}
	}
	if err := dockerapi.StartContainerByName(ctx, name); err == nil {
		return Result{OK: true, Output: ""}
	}
	return run(ctx, ".", "docker", "start", name)
}

// ContainerStop runs `docker stop` with a 10s grace period.
func ContainerStop(ctx context.Context, name string) Result {
	name = strings.TrimSpace(name)
	if name == "" {
		return Result{OK: false, Output: "no container name"}
	}
	if err := dockerapi.StopContainerByName(ctx, name); err == nil {
		return Result{OK: true, Output: ""}
	}
	return run(ctx, ".", "docker", "stop", "-t", "10", name)
}

func ContainerRemove(ctx context.Context, name string) Result {
	name = strings.TrimSpace(name)
	if name == "" {
		return Result{OK: false, Output: "no container name"}
	}
	if err := dockerapi.RemoveContainerByName(ctx, name); err == nil {
		return Result{OK: true, Output: ""}
	}
	return run(ctx, ".", "docker", "rm", "-f", name)
}

func DockerLogs(ctx context.Context, container string, tail int) Result {
	if tail <= 0 {
		tail = 400
	}
	if strings.TrimSpace(container) == "" {
		return Result{OK: false, Output: "no container selected"}
	}
	return run(ctx, ".", "docker", "logs", "-t", "--tail", fmt.Sprintf("%d", tail), container)
}

type PruneOptions struct {
	Containers bool
	Images     bool
	BuildCache bool
}

func DefaultPruneOptions() PruneOptions {
	return PruneOptions{Containers: true, Images: true, BuildCache: false}
}

func DockerPruneWithOptions(ctx context.Context, opts PruneOptions) Result {
	if !opts.Containers && !opts.Images && !opts.BuildCache {
		return Result{OK: true, Output: "No cleanup options selected."}
	}

	var parts []string
	ok := true

	if opts.Containers {
		r := run(ctx, ".", "docker", "container", "prune", "-f")
		if strings.TrimSpace(r.Output) != "" {
			parts = append(parts, "[containers]\n"+r.Output)
		}
		ok = ok && r.OK
	}
	if opts.Images {
		// Only prune dangling untagged images, never purge tagged runtime images like nextdeploy-php
		r := run(ctx, ".", "docker", "image", "prune", "-f")
		if strings.TrimSpace(r.Output) != "" {
			parts = append(parts, "[images]\n"+r.Output)
		}
		ok = ok && r.OK
	}
	if opts.BuildCache {
		// `builder prune -a -f` removes all build cache layers including ones
		// still referenced by image manifests, matching the "-a" on images.
		r := run(ctx, ".", "docker", "builder", "prune", "-a", "-f")
		if strings.TrimSpace(r.Output) != "" {
			parts = append(parts, "[build cache]\n"+r.Output)
		}
		ok = ok && r.OK
	}

	out := strings.Join(parts, "\n\n")
	if strings.TrimSpace(out) == "" {
		out = "No cleanup output."
	}
	return Result{OK: ok, Output: out}
}

// DockerExecWorkDirWithStdin executes a shell command inside a container with optional stdin.
func DockerExecWorkDirWithStdin(ctx context.Context, container, shellCmd, workDir string, stdin io.Reader) Result {
	container = strings.TrimSpace(container)
	shellCmd = strings.TrimSpace(shellCmd)
	workDir = strings.TrimSpace(workDir)
	if container == "" {
		return Result{OK: false, Output: "no container selected"}
	}
	if shellCmd == "" {
		return Result{OK: false, Output: "empty command"}
	}
	var args []string
	if workDir != "" {
		args = []string{"docker", "exec", "-i", "-w", workDir, container, "sh", "-c", shellCmd}
	} else {
		args = []string{"docker", "exec", "-i", container, "sh", "-c", shellCmd}
	}
	// Try with sh -c first
	r := runutil.RunWithStdin(ctx, ".", nil, stdin, args...)
	if !r.OK && strings.Contains(r.Output, "executable file not found") {
		// Fallback: try running the command directly without shell
		parts := strings.Fields(shellCmd)
		if len(parts) > 0 {
			base := []string{"docker", "exec", "-i"}
			if workDir != "" {
				base = append(base, "-w", workDir)
			}
			base = append(base, container)
			r = runutil.RunWithStdin(ctx, ".", nil, stdin, append(base, parts...)...)
		}
	}
	return r
}

// DockerExecArgs executes a command with direct arguments (no shell interpretation) inside a container.
func DockerExecArgs(ctx context.Context, container string, cmdArgs []string, workDir string, stdin io.Reader) Result {
	container = strings.TrimSpace(container)
	workDir = strings.TrimSpace(workDir)
	if container == "" {
		return Result{OK: false, Output: "no container selected"}
	}
	if len(cmdArgs) == 0 {
		return Result{OK: false, Output: "empty command"}
	}
	base := []string{"docker", "exec", "-i"}
	if workDir != "" {
		base = append(base, "-w", workDir)
	}
	base = append(base, container)
	return runutil.RunWithStdin(ctx, ".", nil, stdin, append(base, cmdArgs...)...)
}

// DockerExecUserWorkDirWithStdin executes a command inside a container with specific user, workDir, and stdin.
func DockerExecUserWorkDirWithStdin(ctx context.Context, container, user, shellCmd, workDir string, stdin io.Reader) Result {
	container = strings.TrimSpace(container)
	shellCmd = strings.TrimSpace(shellCmd)
	workDir = strings.TrimSpace(workDir)
	user = strings.TrimSpace(user)
	if container == "" {
		return Result{OK: false, Output: "no container selected"}
	}
	if shellCmd == "" {
		return Result{OK: false, Output: "empty command"}
	}
	base := []string{"docker", "exec", "-i"}
	if user != "" {
		base = append(base, "-u", user)
	}
	if workDir != "" {
		base = append(base, "-w", workDir)
	}
	base = append(base, container, "sh", "-c", shellCmd)
	r := runutil.RunWithStdin(ctx, ".", nil, stdin, base...)
	if !r.OK && strings.Contains(r.Output, "executable file not found") {
		parts := strings.Fields(shellCmd)
		if len(parts) > 0 {
			fallback := []string{"docker", "exec", "-i"}
			if user != "" {
				fallback = append(fallback, "-u", user)
			}
			if workDir != "" {
				fallback = append(fallback, "-w", workDir)
			}
			fallback = append(fallback, container)
			r = runutil.RunWithStdin(ctx, ".", nil, stdin, append(fallback, parts...)...)
		}
	}
	return r
}

// DockerExecUserArgs executes a command with direct args with specific user, workDir, and stdin.
func DockerExecUserArgs(ctx context.Context, container, user string, cmdArgs []string, workDir string, stdin io.Reader) Result {
	container = strings.TrimSpace(container)
	workDir = strings.TrimSpace(workDir)
	user = strings.TrimSpace(user)
	if container == "" {
		return Result{OK: false, Output: "no container selected"}
	}
	if len(cmdArgs) == 0 {
		return Result{OK: false, Output: "empty command"}
	}
	base := []string{"docker", "exec", "-i"}
	if user != "" {
		base = append(base, "-u", user)
	}
	if workDir != "" {
		base = append(base, "-w", workDir)
	}
	base = append(base, container)
	return runutil.RunWithStdin(ctx, ".", nil, stdin, append(base, cmdArgs...)...)
}

func DockerExecWorkDir(ctx context.Context, container, shellCmd, workDir string) Result {
	return DockerExecWorkDirWithStdin(ctx, container, shellCmd, workDir, nil)
}

func DockerExec(ctx context.Context, container, shellCmd string) Result {
	return DockerExecWorkDir(ctx, container, shellCmd, "")
}
