package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"panel/internal/db"
	"panel/internal/dockerx"
	"panel/internal/gitx"

	"github.com/gofiber/fiber/v2"
)

type githubPushPayload struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		HTMLURL  string `json:"html_url"`
		Private  bool   `json:"private"`
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type gitlabPushPayload struct {
	ObjectKind string `json:"object_kind"`
	Ref        string `json:"ref"`
	Project    struct {
		PathWithNamespace string `json:"path_with_namespace"`
	} `json:"project"`
}

func gitSaveErr(c *fiber.Ctx, status int, appID, msg string) error {
	if WantsJSON(c) {
		return c.Status(status).JSON(fiber.Map{"ok": false, "error": msg})
	}
	if status >= 500 {
		return c.Status(status).SendString(msg)
	}
	SetFlashError(c, msg)
	return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
}

func (p *Panel) GitConfigSave(c *fiber.Ctx) error {
	appID := c.Params("id")
	if _, err := p.DB.GetApp(c.UserContext(), appID); err != nil {
		return gitSaveErr(c, fiber.StatusNotFound, appID, "app not found")
	}
	authMode := strings.TrimSpace(c.FormValue("auth_mode"))
	switch authMode {
	case "public", "github_app", "gitlab_token":
	default:
		authMode = "public"
	}
	repoURL := NormalizeRepoURL(c.FormValue("repo_url"))
	if repoURL == "" {
		return gitSaveErr(c, fiber.StatusBadRequest, appID, "repo url required")
	}
	// Determine base provider name from auth mode.
	providerName := "github"
	if authMode == "gitlab_token" {
		providerName = "gitlab"
	}
	cfg := db.AppGitConfig{
		AppID:        appID,
		Provider:     providerName,
		RepoURL:      repoURL,
		RepoFullName: RepoFullNameFromURL(repoURL),
		Branch:       NormalizeBranch(c.FormValue("branch")),
		AuthMode:     authMode,
		AutoDeploy:   c.FormValue("auto_deploy") == "on" || c.FormValue("auto_deploy") == "true",
	}
	if pid := strings.TrimSpace(c.FormValue("git_provider_id")); pid != "" {
		if parsed, err := strconv.ParseInt(pid, 10, 64); err == nil && parsed > 0 {
			cfg.GitProviderID = parsed
		}
	}
	var selectedProvider db.GitProvider
	if cfg.GitProviderID > 0 {
		u, ok := CurrentUser(c)
		if !ok {
			return gitSaveErr(c, fiber.StatusUnauthorized, appID, "unauthorized")
		}
		provider, perr := p.DB.GetGitProvider(c.UserContext(), cfg.GitProviderID)
		if perr != nil {
			return gitSaveErr(c, fiber.StatusBadRequest, appID, "Selected Git provider not found")
		}
		if u.Role != db.RoleAdmin && (provider.UserID == nil || *provider.UserID != u.ID) {
			return gitSaveErr(c, fiber.StatusForbidden, appID, "forbidden")
		}
		selectedProvider = provider
	}
	old, oldCfgErr := p.DB.GetAppGitConfig(c.UserContext(), appID)
	formSec := strings.TrimSpace(c.FormValue("webhook_secret"))
	if oldCfgErr == nil && strings.TrimSpace(old.WebhookSecret) != "" {
		cfg.WebhookSecret = old.WebhookSecret
	} else if formSec != "" {
		cfg.WebhookSecret = formSec
	} else {
		cfg.WebhookSecret = RandomHex(16)
	}
	if cfg.AuthMode == "github_app" && cfg.GitProviderID > 0 {
		cfg.Provider = "github"
		if strings.TrimSpace(selectedProvider.Token) != "" {
			cfg.Token = strings.TrimSpace(selectedProvider.Token)
		} else {
			detail, derr := p.DB.GetGitHubProviderDetail(c.UserContext(), cfg.GitProviderID)
			if derr != nil {
				return gitSaveErr(c, fiber.StatusBadRequest, appID, "Selected GitHub provider is not ready yet")
			}
			cfg.AppGitID = detail.GitHubAppID
			cfg.InstallationID = detail.InstallationID
			cfg.PrivateKeyPEM = detail.PrivateKeyPEM
			if strings.TrimSpace(detail.WebhookSecret) != "" {
				cfg.WebhookSecret = detail.WebhookSecret
			}
		}
	}
	if cfg.AuthMode == "gitlab_token" && cfg.GitProviderID > 0 {
		if strings.TrimSpace(selectedProvider.Token) == "" {
			return gitSaveErr(c, fiber.StatusBadRequest, appID, "Selected GitLab provider has no token — reconnect from Git Providers page")
		}
		cfg.Provider = "gitlab"
	}
	if err := p.DB.UpsertAppGitConfig(c.UserContext(), cfg); err != nil {
		return gitSaveErr(c, fiber.StatusInternalServerError, appID, err.Error())
	}
	if oldCfgErr == nil && old.SyncPaused {
		// Git sync is off: keep the edited credentials/branch, but do not clone/pull or switch the source.
		if WantsJSON(c) {
			return c.JSON(fiber.Map{"ok": true, "message": "Git configuration saved", "webhook_secret": cfg.WebhookSecret})
		}
		SetFlash(c, "saved")
		return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
	}
	isPHP := p.DB.IsPHPSite(c.UserContext(), appID)
	// First-time Git setup for compose apps: remove file-upload workspace so the clone is the single source of truth.
	// Never wipe PHP/WordPress htdocs/ on connect.
	if oldCfgErr != nil && !isPHP {
		if err := p.Store.ClearUploadedProjectForGitSource(appID); err != nil {
			return gitSaveErr(c, fiber.StatusInternalServerError, appID, err.Error())
		}
	}
	// For GitHub Apps (PrivateKeyPEM != ""), /webhooks/github/provider already receives push events.
	// For connected GitHub OAuth / PAT tokens (Token != ""), best-effort auto-configure the repo webhook.
	if cfg.AuthMode == "github_app" && cfg.AutoDeploy && cfg.PrivateKeyPEM == "" && cfg.Token != "" {
		_ = p.ensureRepoWebhook(c.UserContext(), c, appID, cfg)
	}

	// If the repository URL changed, drop the old checkout so the next sync clones the new remote.
	if oldCfgErr == nil && strings.TrimSpace(old.RepoURL) != "" &&
		NormalizeRepoURL(old.RepoURL) != NormalizeRepoURL(cfg.RepoURL) {
		_ = os.RemoveAll(p.AppCheckoutPath(appID))
	}

	if isPHP {
		if WantsJSON(c) {
			return c.JSON(fiber.Map{"ok": true, "message": "Git configuration saved (run Sync or Push to transfer htdocs/)", "webhook_secret": cfg.WebhookSecret})
		}
		SetFlash(c, "saved")
		return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
	}

	// Mark app as git-sourced
	_ = p.DB.SetAppSourceType(c.UserContext(), appID, "git")

	// Best practice: persist config then immediately materialize workspace (clone/fetch) so branch/URL changes apply.
	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Minute)
	defer cancel()
	if _, err := p.SyncGitAppSource(ctx, appID); err != nil {
		if WantsJSON(c) {
			return c.Status(400).JSON(fiber.Map{"ok": false, "error": "Configuration saved, but repository sync failed: " + err.Error()})
		}
		SetFlashError(c, "Configuration saved, but repository sync failed: "+err.Error())
		return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
	}
	p.InvalidateAfterAppWorkspaceChange(appID)
	if WantsJSON(c) {
		return c.JSON(fiber.Map{"ok": true, "message": "Configuration saved and repository synced", "webhook_secret": cfg.WebhookSecret})
	}
	SetFlash(c, "saved_synced")
	return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
}

func (p *Panel) GitConfigDelete(c *fiber.Ctx) error {
	appID := c.Params("id")
	if _, err := p.DB.GetApp(c.UserContext(), appID); err != nil {
		return c.Status(fiber.StatusNotFound).SendString("app not found")
	}
	if err := p.DB.DeleteAppGitConfig(c.UserContext(), appID); err != nil {
		return c.Status(500).SendString(err.Error())
	}
	// Revert to files source
	_ = p.DB.SetAppSourceType(c.UserContext(), appID, "files")
	if WantsJSON(c) {
		return c.JSON(fiber.Map{"ok": true})
	}
	return c.Redirect(fmt.Sprintf("/apps/%s?tab=overview", appID))
}

func (p *Panel) AppCheckoutPath(appID string) string {
	return filepath.Join(p.Store.ReservedPath(appID), "repo")
}

func (p *Panel) ensureGitWorkspace(appID string) error {
	return os.MkdirAll(p.Store.ReservedPath(appID), 0o750)
}

func (p *Panel) SyncGitAppSource(ctx context.Context, appID string) (string, error) {
	cfg, err := p.DB.GetAppGitConfig(ctx, appID)
	if err != nil {
		return "", err
	}
	if cfg.SyncPaused {
		return "", ErrGitSyncPaused
	}
	if err := p.ensureGitWorkspace(appID); err != nil {
		return "", err
	}
	repoDir := p.AppCheckoutPath(appID)

	_ = os.Remove(filepath.Join(repoDir, ".git", "index.lock"))

	token, err := p.resolveGitAuthToken(ctx, cfg)
	if err != nil {
		return "", err
	}
	runSyncGit := func(mode, tok string) gitx.Result {
		if gitx.RepoExists(repoDir) {
			return gitx.Pull(ctx, repoDir, cfg.Branch, mode, tok)
		}
		_ = os.RemoveAll(repoDir)
		return gitx.Clone(ctx, repoDir, cfg.RepoURL, cfg.Branch, mode, tok)
	}
	res := runSyncGit(cfg.AuthMode, token)
	if !res.OK {
		out := res.Output
		lowerOut := strings.ToLower(out)
		authOrNotFound := strings.Contains(lowerOut, "could not read username") ||
			strings.Contains(lowerOut, "authentication failed") ||
			strings.Contains(lowerOut, "not found") ||
			strings.Contains(lowerOut, "terminal prompts disabled")
		// If a public repo was mistakenly linked to an unrelated GitHub App / token, try unauthenticated public access.
		if authOrNotFound && cfg.AuthMode != "public" {
			if pubRes := runSyncGit("public", ""); pubRes.OK {
				res = pubRes
				cfg.AuthMode = "public"
				cfg.GitProviderID = 0
				cfg.Token = ""
				cfg.AppGitID = ""
				cfg.InstallationID = ""
				cfg.PrivateKeyPEM = ""
			}
		}
	}
	if !res.OK {
		out := res.Output
		lowerOut := strings.ToLower(out)
		if strings.Contains(lowerOut, "could not read username") ||
			strings.Contains(lowerOut, "authentication failed") ||
			strings.Contains(lowerOut, "not found") ||
			strings.Contains(lowerOut, "terminal prompts disabled") {

			friendly := fmt.Sprintf("Repository sync failed. This repository appears to be private or requires authorization. Please configure the correct 'Access mode' (e.g. GitHub App or Access Token) instead of 'Public', or verify your credentials. Git error:\n%s", out)
			return out, errors.New(friendly)
		}
		return res.Output, errors.New(res.Output)
	}
	// Restore workspace .env from the panel DB after clone/pull so git checkout/clean cannot drop or replace it.
	panelEnv, _ := p.DB.GetPanelEnv(ctx, appID)
	_ = p.SyncWorkspaceEnvFromPanel(appID, repoDir, panelEnv)
	commit := gitx.CurrentCommit(ctx, repoDir)
	cfg.LastDeployRef = commit
	_ = p.DB.UpsertAppGitConfig(ctx, cfg)
	if p.DB.IsPHPSite(ctx, appID) {
		htdocsDir := filepath.Join(p.Store.Path(appID), "htdocs")
		if err := syncRepoIntoHtdocs(repoDir, htdocsDir); err != nil {
			return res.Output, fmt.Errorf("pulled repo, but failed to sync htdocs: %w", err)
		}
		if p.PHP != nil {
			if site, serr := p.DB.GetPHPSite(ctx, appID); serr == nil {
				p.PHP.FixOwnership(site)
			}
		}
	}
	return res.Output, nil
}

// syncRepoIntoHtdocs copies files from a Git checkout into a PHP/WordPress htdocs/ directory
// while preserving .env files, an existing wp-config.php, and existing runtime uploads.
func syncRepoIntoHtdocs(repoDir, htdocsDir string) error {
	if err := os.MkdirAll(htdocsDir, 0o750); err != nil {
		return err
	}
	return filepath.WalkDir(repoDir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(repoDir, path)
		if rerr != nil || rel == "." {
			return rerr
		}
		slash := filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(htdocsDir, rel), 0o750)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if slash == ".env" || strings.HasPrefix(filepath.Base(slash), ".env.") {
			return nil
		}
		dst := filepath.Join(htdocsDir, rel)
		if slash == "wp-config.php" {
			if _, serr := os.Stat(dst); serr == nil {
				return nil
			}
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		return copyFilePreserve(path, dst, info)
	})
}

func (p *Panel) resolveGitAuthToken(ctx context.Context, cfg db.AppGitConfig) (string, error) {
	if cfg.AuthMode == "public" {
		return "", nil
	}
	if cfg.AuthMode == "github_app" {
		if cfg.GitProviderID > 0 {
			provider, pErr := p.DB.GetGitProvider(ctx, cfg.GitProviderID)
			if pErr == nil && strings.TrimSpace(provider.Token) != "" {
				return strings.TrimSpace(provider.Token), nil
			}
			detail, err := p.DB.GetGitHubProviderDetail(ctx, cfg.GitProviderID)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(detail.InstallationID) != "" {
				cfg.InstallationID = detail.InstallationID
			}
			if strings.TrimSpace(detail.GitHubAppID) != "" {
				cfg.AppGitID = detail.GitHubAppID
			}
			if strings.TrimSpace(detail.PrivateKeyPEM) != "" {
				cfg.PrivateKeyPEM = detail.PrivateKeyPEM
			}
		}
		return gitx.MintGitHubInstallationToken(ctx, cfg.AppGitID, cfg.InstallationID, cfg.PrivateKeyPEM)
	}
	if cfg.AuthMode == "gitlab_token" && cfg.GitProviderID > 0 {
		return p.EnsureFreshGitLabToken(ctx, cfg.GitProviderID)
	}
	if cfg.GitProviderID > 0 && strings.TrimSpace(cfg.Token) == "" {
		provider, err := p.DB.GetGitProvider(ctx, cfg.GitProviderID)
		if err == nil {
			return strings.TrimSpace(provider.Token), nil
		}
	}
	return strings.TrimSpace(cfg.Token), nil
}

type githubRepoHook struct {
	ID     int64 `json:"id"`
	Config struct {
		URL string `json:"url"`
	} `json:"config"`
}

type githubInstallationRepository struct {
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
}

type githubInstallationRepositoriesResponse struct {
	TotalCount   int                            `json:"total_count"`
	Repositories []githubInstallationRepository `json:"repositories"`
}

type githubBranch struct {
	Name string `json:"name"`
}

func githubAPIRequest(ctx context.Context, method, rawURL, token string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "NextDeploy-ControlPlane/2.5")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return data, resp.StatusCode, nil
}

type githubWebhookAPIError struct {
	Op     string
	Status int
	Body   string
}

func (e *githubWebhookAPIError) Error() string {
	return fmt.Sprintf("github webhook %s failed: HTTP %d: %s", e.Op, e.Status, strings.TrimSpace(e.Body))
}

func (e *githubWebhookAPIError) IsPermissionDenied() bool {
	if e == nil {
		return false
	}
	body := strings.ToLower(strings.TrimSpace(e.Body))
	return e.Status == http.StatusForbidden &&
		(strings.Contains(body, "resource not accessible by integration") || strings.Contains(body, "forbidden"))
}

func friendlyGitHubWebhookSetupError(err error) string {
	var apiErr *githubWebhookAPIError
	if !errors.As(err, &apiErr) || !apiErr.IsPermissionDenied() {
		return err.Error()
	}
	return "Configuration saved, but NextDeploy could not manage the repository webhook automatically. GitHub returned 403 \"Resource not accessible by integration\". This usually means the installed GitHub App does not have repository webhook/admin access for this repo. Auto deploy on push was disabled for now. Reinstall or update the provider with repository Administration write access, then save again."
}

func (p *Panel) ensureRepoWebhook(ctx context.Context, c *fiber.Ctx, appID string, cfg db.AppGitConfig) error {
	if cfg.Provider != "github" || cfg.AuthMode != "github_app" || cfg.RepoFullName == "" {
		return nil
	}
	token, err := p.resolveGitAuthToken(ctx, cfg)
	if err != nil {
		return err
	}
	parts := strings.SplitN(cfg.RepoFullName, "/", 2)
	if len(parts) != 2 {
		return nil
	}
	hookURL := p.appWebhookURL(c, appID)
	listURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/hooks", parts[0], parts[1])
	body, status, err := githubAPIRequest(ctx, http.MethodGet, listURL, token, nil)
	if err != nil {
		return err
	}
	if status >= 300 {
		return &githubWebhookAPIError{Op: "list", Status: status, Body: string(body)}
	}
	var hooks []githubRepoHook
	if err := json.Unmarshal(body, &hooks); err != nil {
		return err
	}
	payload := map[string]any{
		"active": true,
		"events": []string{"push"},
		"config": map[string]any{
			"url":          hookURL,
			"content_type": "json",
			"secret":       cfg.WebhookSecret,
			"insecure_ssl": "0",
		},
	}
	for _, hook := range hooks {
		if strings.EqualFold(strings.TrimSpace(hook.Config.URL), hookURL) {
			updateURL := fmt.Sprintf("%s/%d", listURL, hook.ID)
			resBody, resStatus, err := githubAPIRequest(ctx, http.MethodPatch, updateURL, token, payload)
			if err != nil {
				return err
			}
			if resStatus >= 300 {
				return &githubWebhookAPIError{Op: "update", Status: resStatus, Body: string(resBody)}
			}
			return nil
		}
	}
	resBody, resStatus, err := githubAPIRequest(ctx, http.MethodPost, listURL, token, payload)
	if err != nil {
		return err
	}
	if resStatus >= 300 {
		return &githubWebhookAPIError{Op: "create", Status: resStatus, Body: string(resBody)}
	}
	return nil
}

func (p *Panel) AppGitProviderRepos(c *fiber.Ctx) error {
	appID := strings.TrimSpace(c.Params("id"))
	if _, err := p.RequireAppAccess(c, appID, db.CollabRoleViewer); err != nil {
		return nil
	}
	u, ok := CurrentUser(c)
	if !ok {
		return c.Status(401).JSON(fiber.Map{"error": "unauthorized"})
	}
	pid, err := strconv.ParseInt(c.Params("pid"), 10, 64)
	if err != nil || pid <= 0 {
		return c.Status(400).JSON(fiber.Map{"error": "invalid provider"})
	}
	provider, err := p.DB.GetGitProvider(c.UserContext(), pid)
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "provider not found"})
	}
	if u.Role != db.RoleAdmin && (provider.UserID == nil || *provider.UserID != u.ID) {
		return c.Status(403).JSON(fiber.Map{"error": "forbidden"})
	}
	if provider.Provider == "gitlab" {
		return p.AppGitLabProviderRepos(c)
	}
	if provider.Provider != "github" {
		return c.Status(400).JSON(fiber.Map{"error": "repository picker is only available for GitHub App or GitLab providers"})
	}

	var token string
	var reposEndpoint string

	if strings.TrimSpace(provider.Token) != "" {
		token = strings.TrimSpace(provider.Token)
		reposEndpoint = "https://api.github.com/user/repos?per_page=100&sort=updated"
	} else {
		detail, err := p.DB.GetGitHubProviderDetail(c.UserContext(), pid)
		if err != nil {
			return c.Status(404).JSON(fiber.Map{"error": "github provider details not found"})
		}
		if strings.TrimSpace(detail.InstallationID) == "" {
			return c.Status(400).JSON(fiber.Map{"error": "install the GitHub App first from the Git Providers page"})
		}
		minted, err := gitx.MintGitHubInstallationToken(c.UserContext(), detail.GitHubAppID, detail.InstallationID, detail.PrivateKeyPEM)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": err.Error()})
		}
		token = minted
		reposEndpoint = "https://api.github.com/installation/repositories?per_page=100"
	}

	body, status, err := githubAPIRequest(c.UserContext(), http.MethodGet, reposEndpoint, token, nil)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": err.Error()})
	}
	if status >= 300 {
		return c.Status(status).JSON(fiber.Map{"error": strings.TrimSpace(string(body))})
	}
	if strings.TrimSpace(provider.Token) != "" {
		var list []githubInstallationRepository
		if err := json.Unmarshal(body, &list); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": "failed to parse repositories: " + err.Error()})
		}
		return c.JSON(fiber.Map{"repos": list})
	}
	var payload githubInstallationRepositoriesResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return c.Status(500).JSON(fiber.Map{"error": err.Error()})
	}
	return c.JSON(fiber.Map{"repos": payload.Repositories})
}

func (p *Panel) AppGitProviderBranches(c *fiber.Ctx) error {
	appID := strings.TrimSpace(c.Params("id"))
	if _, err := p.RequireAppAccess(c, appID, db.CollabRoleViewer); err != nil {
		return nil
	}
	u, ok := CurrentUser(c)
	if !ok {
		return c.Status(401).JSON(fiber.Map{"error": "unauthorized"})
	}
	pid, err := strconv.ParseInt(c.Params("pid"), 10, 64)
	if err != nil || pid <= 0 {
		return c.Status(400).JSON(fiber.Map{"error": "invalid provider"})
	}
	provider, err := p.DB.GetGitProvider(c.UserContext(), pid)
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"error": "provider not found"})
	}
	if u.Role != db.RoleAdmin && (provider.UserID == nil || *provider.UserID != u.ID) {
		return c.Status(403).JSON(fiber.Map{"error": "forbidden"})
	}
	if provider.Provider == "gitlab" {
		return p.AppGitLabProviderBranches(c)
	}
	repoFullName := strings.TrimSpace(c.Query("repo"))
	parts := strings.SplitN(repoFullName, "/", 2)
	if len(parts) != 2 {
		return c.Status(400).JSON(fiber.Map{"error": "invalid repo"})
	}
	if provider.Provider != "github" {
		return c.Status(400).JSON(fiber.Map{"error": "branch picker is only available for GitHub App or GitLab providers"})
	}

	var token string
	if strings.TrimSpace(provider.Token) != "" {
		token = strings.TrimSpace(provider.Token)
	} else {
		detail, err := p.DB.GetGitHubProviderDetail(c.UserContext(), pid)
		if err != nil {
			return c.Status(404).JSON(fiber.Map{"error": "github provider details not found"})
		}
		minted, err := gitx.MintGitHubInstallationToken(c.UserContext(), detail.GitHubAppID, detail.InstallationID, detail.PrivateKeyPEM)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": err.Error()})
		}
		token = minted
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/branches?per_page=100", parts[0], parts[1])
	body, status, err := githubAPIRequest(c.UserContext(), http.MethodGet, endpoint, token, nil)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"error": err.Error()})
	}
	if status >= 300 {
		return c.Status(status).JSON(fiber.Map{"error": strings.TrimSpace(string(body))})
	}
	var branches []githubBranch
	if err := json.Unmarshal(body, &branches); err != nil {
		return c.Status(500).JSON(fiber.Map{"error": err.Error()})
	}
	names := make([]string, 0, len(branches))
	for _, b := range branches {
		if strings.TrimSpace(b.Name) != "" {
			names = append(names, b.Name)
		}
	}
	return c.JSON(fiber.Map{"branches": names})
}

func (p *Panel) GitSync(c *fiber.Ctx) error {
	appID := c.Params("id")
	if _, err := p.DB.GetApp(c.UserContext(), appID); err != nil {
		return c.Status(fiber.StatusNotFound).SendString("app not found")
	}
	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Minute)
	defer cancel()
	out, err := p.SyncGitAppSource(ctx, appID)
	if err != nil {
		if WantsJSON(c) {
			return c.Status(400).JSON(fiber.Map{"ok": false, "error": err.Error()})
		}
		if errors.Is(err, ErrGitSyncPaused) {
			SetFlashError(c, err.Error())
			return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
		}
		return c.Status(500).SendString(err.Error())
	}
	p.InvalidateAfterAppWorkspaceChange(appID)
	if WantsJSON(c) {
		return c.JSON(fiber.Map{"ok": true, "output": out})
	}
	SetFlash(c, "synced")
	return c.Redirect(fmt.Sprintf("/apps/%s?tab=git", appID))
}

// PublicGitRemoteBranches fetches branches for any public Git repository via git ls-remote --heads.
func (p *Panel) PublicGitRemoteBranches(c *fiber.Ctx) error {
	appID := strings.TrimSpace(c.Params("id"))
	if _, err := p.RequireAppAccess(c, appID, db.CollabRoleViewer); err != nil {
		return nil
	}
	rawURL := NormalizeRepoURL(strings.TrimSpace(c.Query("url")))
	if rawURL == "" {
		return c.Status(400).JSON(fiber.Map{"ok": false, "error": "url parameter required"})
	}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "git://") {
		return c.Status(400).JSON(fiber.Map{"ok": false, "error": "only http/https/git URLs supported"})
	}

	ctx, cancel := context.WithTimeout(c.UserContext(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "git", "ls-remote", "--heads", "--", rawURL)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return c.Status(400).JSON(fiber.Map{
			"ok":       false,
			"error":    fmt.Sprintf("Failed to list remote branches: %v", err),
			"branches": []string{},
		})
	}

	lines := strings.Split(string(out), "\n")
	branches := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Format: <commit-hash>\trefs/heads/<branch>
		parts := strings.Split(line, "\t")
		if len(parts) >= 2 {
			ref := strings.TrimSpace(parts[1])
			branch := strings.TrimPrefix(ref, "refs/heads/")
			if branch != "" && branch != ref {
				branches = append(branches, branch)
			}
		}
	}
	return c.JSON(fiber.Map{
		"ok":       true,
		"branches": branches,
	})
}

func verifyGitHubSignature(secret string, body []byte, got string) bool {
	if secret == "" || got == "" || !strings.HasPrefix(got, "sha256=") {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(got))
}

func verifyGitLabToken(secret, tokenHeader string) bool {
	s := strings.TrimSpace(secret)
	g := strings.TrimSpace(tokenHeader)
	if s == "" || g == "" {
		return false
	}
	if len(s) != len(g) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(s), []byte(g)) == 1
}

func webhookDeliveryID(c *fiber.Ctx, body []byte, githubMode bool) string {
	if githubMode {
		if id := strings.TrimSpace(c.Get("X-GitHub-Delivery")); id != "" {
			return id
		}
	} else {
		if id := strings.TrimSpace(c.Get("X-Gitlab-Event-UUID")); id != "" {
			return id
		}
	}
	sum := sha256.Sum256(body)
	return "anon-" + hex.EncodeToString(sum[:16])
}

func (p *Panel) GitHubWebhook(c *fiber.Ctx) error {
	startTime := time.Now()
	appID := c.Params("id")
	app, err := p.DB.GetApp(c.UserContext(), appID)
	if err != nil {
		return c.SendStatus(fiber.StatusNotFound)
	}
	cfg, err := p.DB.GetAppGitConfig(c.UserContext(), appID)
	if err != nil {
		return c.SendStatus(fiber.StatusNotFound)
	}
	if cfg.SyncPaused {
		// Git sync is off: the workspace is the deploy source, so a push to the remote must not redeploy.
		return c.SendStatus(fiber.StatusAccepted)
	}
	body := c.Body()
	githubOK := verifyGitHubSignature(cfg.WebhookSecret, body, c.Get("X-Hub-Signature-256"))
	gitlabOK := verifyGitLabToken(cfg.WebhookSecret, c.Get("X-Gitlab-Token"))
	if !githubOK && !gitlabOK {
		return c.SendStatus(fiber.StatusUnauthorized)
	}
	githubMode := githubOK
	deliveryID := webhookDeliveryID(c, body, githubMode)
	if ok, err := p.DB.MarkWebhookDelivery(c.UserContext(), appID, deliveryID); err != nil || !ok {
		return c.SendStatus(fiber.StatusOK)
	}

	provName := "GitHub"
	repoName := cfg.RepoFullName
	if repoName == "" {
		repoName = app.Name
	}
	eventDesc := "push"
	commitSHA := ""
	isPing := false

	if githubMode {
		provName = "GitHub"
		isPing = c.Get("X-GitHub-Event") == "ping"
		if c.Get("X-GitHub-Event") != "push" && c.Get("X-GitHub-Event") != "" {
			eventDesc = c.Get("X-GitHub-Event")
		}
		var payload githubPushPayload
		var pushBranch string
		if err := json.Unmarshal(body, &payload); err == nil {
			if payload.Repository.FullName != "" {
				repoName = payload.Repository.FullName
			}
			if payload.Ref != "" {
				pushBranch = NormalizeBranch(payload.Ref)
				eventDesc = fmt.Sprintf("push (%s)", pushBranch)
			}
			if len(payload.After) >= 7 {
				commitSHA = payload.After[:7]
			}
		}
		if !isPing && c.Get("X-GitHub-Event") != "push" {
			return c.SendStatus(fiber.StatusOK)
		}
		if !isPing {
			if cfg.RepoFullName != "" && repoName != "" && !strings.EqualFold(cfg.RepoFullName, repoName) {
				return c.SendStatus(fiber.StatusAccepted)
			}
			if cfg.Branch != "" && pushBranch != "" && !strings.EqualFold(NormalizeBranch(cfg.Branch), pushBranch) {
				return c.SendStatus(fiber.StatusAccepted)
			}
		}
	} else {
		provName = "GitLab"
		eventDesc = strings.TrimSpace(c.Get("X-Gitlab-Event"))
		if eventDesc == "" {
			eventDesc = "Push Hook"
		}
		var payload gitlabPushPayload
		var pushBranch string
		if err := json.Unmarshal(body, &payload); err == nil {
			if payload.Project.PathWithNamespace != "" {
				repoName = payload.Project.PathWithNamespace
			}
			if payload.Ref != "" {
				pushBranch = NormalizeBranch(payload.Ref)
				eventDesc = fmt.Sprintf("Push Hook (%s)", pushBranch)
			}
			if len(payload.Ref) >= 7 {
				commitSHA = payload.Ref[:7]
			}
		}
		if ev := strings.TrimSpace(c.Get("X-Gitlab-Event")); ev != "" && !strings.EqualFold(ev, "Push Hook") {
			return c.SendStatus(fiber.StatusOK)
		}
		if cfg.RepoFullName != "" && repoName != "" && !strings.EqualFold(cfg.RepoFullName, repoName) {
			return c.SendStatus(fiber.StatusAccepted)
		}
		if cfg.Branch != "" && pushBranch != "" && !strings.EqualFold(NormalizeBranch(cfg.Branch), pushBranch) {
			return c.SendStatus(fiber.StatusAccepted)
		}
	}

	latencyStr := fmt.Sprintf("%dms", time.Since(startTime).Milliseconds())
	_ = p.DB.RecordWebhookDelivery(c.UserContext(), db.WebhookDelivery{
		AppID:      appID,
		DeliveryID: deliveryID,
		Provider:   provName,
		Repo:       repoName,
		Event:      eventDesc,
		SHA:        commitSHA,
		Status:     "200 OK",
		Latency:    latencyStr,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
	})

	if isPing || !cfg.AutoDeploy {
		return c.SendStatus(fiber.StatusAccepted)
	}
	p.triggerWebhookDeploy(app, appID)
	return c.SendStatus(fiber.StatusOK)
}

func (p *Panel) triggerWebhookDeploy(app db.App, appID string) {
	go func() {
		bg := context.Background()
		v, _ := p.ComposeMu.LoadOrStore(appID, &sync.Mutex{})
		mu := v.(*sync.Mutex)
		mu.Lock()
		defer mu.Unlock()

		gitOut, err := p.SyncGitAppSource(bg, appID)
		if err != nil {
			_ = p.DB.InsertDeployLog(bg, appID, "Webhook sync", false, err.Error())
			return
		}
		p.InvalidateAfterAppWorkspaceChange(appID)
		if p.DB.IsPHPSite(bg, appID) {
			if p.PHP != nil {
				p.PHP.ReloadCaddy(bg)
			}
			_ = p.DB.InsertDeployLog(bg, appID, "Webhook sync", true, gitOut)
			return
		}
		gitPreamble := strings.TrimSpace(gitOut)
		if gitPreamble == "" {
			gitPreamble = "Repository sync completed."
		}
		project, paths, err := p.ResolveComposeActionTarget(bg, app, appID, "Redeploy (pull + up)")
		if err != nil {
			_ = p.DB.InsertDeployLog(bg, appID, "Webhook deploy", false, err.Error())
			return
		}
		if _, serr := p.StartComposeJob(appID, project, paths, "Webhook redeploy", dockerx.ComposePullUp, gitPreamble); serr != nil {
			_ = p.DB.InsertDeployLog(bg, appID, "Webhook deploy", false, serr.Error())
		}
	}()
}

const (
	maxGitRepoBlobJSON     = 512 << 10 // JSON text preview in UI
	maxGitRepoBlobDownload = 32 << 20  // raw download limit
)

func (p *Panel) gitRepoBrowserGate(c *fiber.Ctx, appID string) int {
	if _, err := p.DB.GetApp(c.UserContext(), appID); err != nil {
		return fiber.StatusNotFound
	}
	if !p.IsGitApp(c.UserContext(), appID) {
		return fiber.StatusBadRequest
	}
	if _, err := p.DB.GetAppGitConfig(c.UserContext(), appID); err != nil {
		return fiber.StatusNotFound
	}
	if !gitx.RepoExists(p.AppCheckoutPath(appID)) {
		return fiber.StatusNotFound
	}
	return 0
}

// GitRepoTree returns directory listing JSON for the checked-out repository (read-only; .git hidden).
func (p *Panel) GitRepoTree(c *fiber.Ctx) error {
	appID := c.Params("id")
	if code := p.gitRepoBrowserGate(c, appID); code != 0 {
		msg := "not available"
		if code == fiber.StatusNotFound {
			msg = "repository not available; run Sync first"
		}
		return c.Status(code).JSON(fiber.Map{"error": msg})
	}
	rel := c.Query("path", "")
	children, err := p.Store.ListGitRepoChildren(appID, rel)
	if err != nil {
		if errors.Is(err, os.ErrInvalid) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid path"})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	type row struct {
		Name    string `json:"name"`
		RelPath string `json:"rel_path"`
		IsDir   bool   `json:"is_dir"`
		Size    int64  `json:"size"`
		ModTime int64  `json:"mod_ts"`
		Perms   string `json:"perms"`
	}
	out := make([]row, 0, len(children))
	for _, ch := range children {
		out = append(out, row{
			Name:    ch.Name,
			RelPath: ch.RelPath,
			IsDir:   ch.IsDir,
			Size:    ch.Size,
			ModTime: ch.ModTime.Unix() * 1000,
			Perms:   ch.Perms,
		})
	}
	parent := p.Store.ParentRel(rel)
	return c.JSON(fiber.Map{
		"path":    rel,
		"parent":  parent,
		"entries": out,
	})
}

// GitRepoBlob returns JSON with file text for the UI preview, or metadata for binary/oversized files.
func (p *Panel) GitRepoBlob(c *fiber.Ctx) error {
	appID := c.Params("id")
	if code := p.gitRepoBrowserGate(c, appID); code != 0 {
		return c.Status(code).JSON(fiber.Map{"error": "repository not available"})
	}
	rel := c.Query("path", "")
	if strings.TrimSpace(rel) == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "path required"})
	}
	full, err := p.Store.SafeGitRepoFilePath(appID, rel)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid path"})
	}
	st, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "not found"})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	if st.IsDir() {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "not a file"})
	}
	name := filepath.Base(rel)
	rawURL := fmt.Sprintf("/apps/%s/git/raw?path=%s", appID, url.QueryEscape(rel))
	if st.Size() > maxGitRepoBlobJSON {
		return c.JSON(fiber.Map{
			"path":         rel,
			"name":         name,
			"size":         st.Size(),
			"too_large":    true,
			"max_bytes":    maxGitRepoBlobJSON,
			"raw_url":      rawURL,
			"download_url": rawURL + "&download=1",
		})
	}
	f, err := os.Open(full)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
	}
	preview, isBinary := GitRepoBlobPreviewText(b)
	if isBinary {
		return c.JSON(fiber.Map{
			"path":         rel,
			"name":         name,
			"size":         st.Size(),
			"binary":       true,
			"raw_url":      rawURL,
			"download_url": rawURL + "&download=1",
		})
	}
	return c.JSON(fiber.Map{
		"path":         rel,
		"name":         name,
		"size":         st.Size(),
		"text":         preview,
		"truncated":    false,
		"binary":       false,
		"raw_url":      rawURL,
		"download_url": rawURL + "&download=1",
	})
}

// GitRepoRaw serves a single file from the git checkout (inline or attachment).
func (p *Panel) GitRepoRaw(c *fiber.Ctx) error {
	appID := c.Params("id")
	if code := p.gitRepoBrowserGate(c, appID); code != 0 {
		return c.Status(code).SendString("repository not available")
	}
	rel := c.Query("path", "")
	if strings.TrimSpace(rel) == "" {
		return c.Status(fiber.StatusBadRequest).SendString("path required")
	}
	full, err := p.Store.SafeGitRepoFilePath(appID, rel)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).SendString("invalid path")
	}
	st, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return c.Status(fiber.StatusNotFound).SendString("not found")
		}
		return c.Status(fiber.StatusInternalServerError).SendString(err.Error())
	}
	if st.IsDir() {
		return c.Status(fiber.StatusBadRequest).SendString("not a file")
	}
	download := c.Query("download") == "1"
	maxSz := int64(maxGitRepoBlobJSON)
	if download {
		maxSz = maxGitRepoBlobDownload
	}
	if st.Size() > maxSz {
		if !download {
			return c.Status(fiber.StatusRequestEntityTooLarge).SendString("file too large for inline view; add ?download=1")
		}
		return c.Status(fiber.StatusRequestEntityTooLarge).SendString("file too large")
	}
	f, err := os.Open(full)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString(err.Error())
	}
	defer f.Close()
	buf, err := io.ReadAll(f)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).SendString(err.Error())
	}
	head := buf
	if len(head) > 512 {
		head = head[:512]
	}
	ct := WorkspaceFileContentType(full, head)
	fn := SafeContentDispositionFilename(rel)
	if download {
		c.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, fn))
	} else {
		c.Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s"`, fn))
	}
	c.Type(ct)
	return c.Send(buf)
}
