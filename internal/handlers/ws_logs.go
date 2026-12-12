package handlers

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"panel/internal/db"
	"panel/internal/dockerapi"
	"panel/internal/logview"
	"panel/internal/phphosting"

	"github.com/fasthttp/websocket"
	fws "github.com/gofiber/contrib/websocket"
	"github.com/gofiber/fiber/v2"
)

// AppLogWebSocket streams live container logs over the Docker Engine API (follow + stdcopy demux),
// avoiding docker CLI / compose subprocess overhead (similar goal to Dokploy's direct docker logs --follow).
func (p *Panel) AppLogWebSocket(c *fws.Conn) {
	appID := strings.TrimSpace(c.Params("id"))
	if appID == "" {
		appID = strings.TrimSpace(c.Query("app"))
	}
	container := strings.TrimPrefix(strings.TrimSpace(c.Query("container")), "/")
	if appID == "" {
		_ = c.WriteMessage(websocket.TextMessage, []byte("missing app id (route or ?app=)"))
		return
	}
	chkCtx, chkCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer chkCancel()
	app, err := p.DB.GetApp(chkCtx, appID)
	if err != nil {
		_ = c.WriteMessage(websocket.TextMessage, []byte("app not found"))
		return
	}

	u, uOk := c.Locals(contextUserKey).(db.User)
	if !uOk {
		_ = c.WriteMessage(websocket.TextMessage, []byte("unauthorized: valid session or Bearer token required"))
		_ = c.Close()
		return
	}
	allowed, aerr := p.CanAccessApp(chkCtx, u.ID, u.Role, app.ID, db.CollabRoleViewer)
	if aerr != nil || !allowed {
		_ = c.WriteMessage(websocket.TextMessage, []byte("forbidden: viewer access required for logs"))
		_ = c.Close()
		return
	}

	tail := strings.TrimSpace(c.Query("tail"))
	if tail == "" {
		tail = "200"
	}
	since := strings.TrimSpace(c.Query("since"))

	source := strings.ToLower(strings.TrimSpace(c.Query("source")))
	isErrorLog := c.Query("error") == "true" || source == "error" || source == "php" || container == "error"

	var logRef string
	if p.PHP != nil {
		if site, serr := p.DB.GetPHPSite(chkCtx, app.ID); serr == nil {
			if isErrorLog {
				follow := c.Query("follow") == "true" || c.Query("follow") == "1"
				p.streamPHPErrorLogWS(c, site, tail, follow)
				return
			}
			if site.SiteType == phphosting.SiteTypeStatic {
				_ = c.WriteMessage(websocket.TextMessage, []byte("static sites do not have a PHP runtime container"))
				_ = c.Close()
				return
			}
			logRef = p.PHP.RuntimeName(site)
		}
	}
	// 1. If container is explicitly provided and belongs to the app:
	if container != "" && container != "all" {
		if p.ContainerBelongsToApp(chkCtx, app.ID, container) {
			logRef = container
		}
	}

	// 2. Search project candidates (active slot project first, then canonical)
	if logRef == "" {
		candidates := p.ComposeProjectCandidates(chkCtx, app, app.ID)
		for _, proj := range candidates {
			if container != "" && container != "all" {
				if cid, rerr := dockerapi.ContainerIDForComposeService(chkCtx, proj, container); rerr == nil && cid != "" {
					logRef = cid
					break
				}
			}
			// If looking for any/default container
			if rows, rerr := dockerapi.ComposePS(chkCtx, proj); rerr == nil && len(rows) > 0 {
				for _, r := range rows {
					if container == "" || container == "all" || r.Service == container {
						logRef = r.Name
						break
					}
				}
				if logRef != "" {
					break
				}
			}
		}
	}

	// 3. Fallback to compose rows probe
	if logRef == "" {
		project, composeRows, composeRes := p.ComposeProjectAndPS(chkCtx, app, app.ID)
		if composeRes.OK && len(composeRows) > 0 {
			for _, r := range composeRows {
				if container == "" || container == "all" || r.Service == container {
					if cid, rerr := dockerapi.ContainerIDForComposeService(chkCtx, project, r.Service); rerr == nil && cid != "" {
						logRef = cid
					} else {
						logRef = r.Name
					}
					break
				}
			}
		}
	}

	if logRef == "" {
		_ = c.WriteMessage(websocket.TextMessage, []byte("no running container found for app"))
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logReader, err := dockerapi.FollowContainerLogsDemuxed(ctx, logRef, tail, since)
	if err != nil {
		_ = c.WriteMessage(websocket.TextMessage, []byte("docker logs: "+err.Error()))
		return
	}
	defer logReader.Close()

	go func() {
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				u, uOk := c.Locals(contextUserKey).(db.User)
				if uOk {
					dbUser, err := p.DB.GetUserByID(ctx, u.ID)
					if err != nil || dbUser.Status == db.UserStatusSuspended {
						cancel()
						_ = c.Close()
						return
					}
				}
				if err := c.WriteControl(websocket.PingMessage, nil, time.Now().Add(8*time.Second)); err != nil {
					return
				}
			}
		}
	}()

	var writeMu sync.Mutex
	writeChunk := func(payload []byte) error {
		if len(payload) == 0 {
			return nil
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		return c.WriteMessage(websocket.TextMessage, payload)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var ansiAccum []byte
		var lineAccum []byte
		buf := make([]byte, 32*1024)
		for {
			n, rerr := logReader.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				cleaned, newAccum := logview.StripDockerLogChunk(ansiAccum, chunk)
				ansiAccum = newAccum
				if len(cleaned) > 0 {
					lineAccum = append(lineAccum, cleaned...)
					emit, rest := splitCompleteLogLines(lineAccum)
					lineAccum = rest
					if len(emit) > 0 {
						if werr := writeChunk(emit); werr != nil {
							cancel()
							return
						}
					}
				}
			}
			if rerr != nil {
				if rerr != io.EOF && ctx.Err() == nil {
					log.Printf("log websocket read error: %v", rerr)
				}
				if flush := logview.FlushDockerLogAccum(ansiAccum); len(flush) > 0 {
					lineAccum = append(lineAccum, flush...)
				}
				if len(lineAccum) > 0 {
					_ = writeChunk(lineAccum)
				}
				return
			}
		}
	}()

	for {
		if _, _, err := c.ReadMessage(); err != nil {
			cancel()
			break
		}
	}
	_ = logReader.Close()
	wg.Wait()
}

// splitCompleteLogLines emits complete newline-terminated log lines and retains any trailing
// partial line until the next chunk arrives (unless the partial buffer exceeds 16 KiB).
func splitCompleteLogLines(buf []byte) (emit, rest []byte) {
	if idx := bytes.LastIndexByte(buf, '\n'); idx >= 0 {
		emit = make([]byte, idx+1)
		copy(emit, buf[:idx+1])
		rem := buf[idx+1:]
		if len(rem) > 0 {
			rest = append([]byte(nil), rem...)
		}
		return emit, rest
	}
	if len(buf) > 16*1024 {
		return buf, nil
	}
	return nil, buf
}

// AppLogsREST returns formatted recent log entries for an app or container, supporting ?since=15m|1h|24h&tail=200.
func (p *Panel) AppLogsREST(c *fiber.Ctx) error {
	appID := strings.TrimSpace(c.Params("id"))
	if appID == "" {
		return c.Status(400).JSON(fiber.Map{"ok": false, "error": "app id required"})
	}
	chkCtx, chkCancel := context.WithTimeout(c.UserContext(), 15*time.Second)
	defer chkCancel()
	app, err := p.DB.GetApp(chkCtx, appID)
	if err != nil {
		return c.Status(404).JSON(fiber.Map{"ok": false, "error": "app not found"})
	}
	// Container logs carry env values and request data: only people who can see this app may read them.
	if u, ok := currentUser(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"ok": false, "error": "unauthorized"})
	} else if allowed, aerr := p.CanAccessApp(chkCtx, u.ID, u.Role, appID, db.CollabRoleViewer); aerr != nil || !allowed {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"ok": false, "error": "forbidden"})
	}

	container := strings.TrimPrefix(strings.TrimSpace(c.Query("container")), "/")
	tailStr := strings.TrimSpace(c.Query("tail"))
	tailLines := 200
	if n, err := strconv.Atoi(tailStr); err == nil && n > 0 {
		tailLines = n
	}
	since := strings.TrimSpace(c.Query("since"))

	var logRef string
	if p.PHP != nil {
		if site, serr := p.DB.GetPHPSite(chkCtx, app.ID); serr == nil {
			if site.SiteType == phphosting.SiteTypeStatic {
				return c.JSON(fiber.Map{"ok": true, "logs": []string{}})
			}
			logRef = p.PHP.RuntimeName(site)
		}
	}
	if logRef == "" && container != "" && container != "all" {
		if p.ContainerBelongsToApp(chkCtx, app.ID, container) {
			logRef = container
		}
	}
	if logRef == "" {
		candidates := p.ComposeProjectCandidates(chkCtx, app, app.ID)
		for _, proj := range candidates {
			if container != "" && container != "all" {
				if cid, rerr := dockerapi.ContainerIDForComposeService(chkCtx, proj, container); rerr == nil && cid != "" {
					logRef = cid
					break
				}
			}
			if rows, rerr := dockerapi.ComposePS(chkCtx, proj); rerr == nil && len(rows) > 0 {
				for _, r := range rows {
					if container == "" || container == "all" || r.Service == container {
						logRef = r.Name
						break
					}
				}
				if logRef != "" {
					break
				}
			}
		}
	}

	if logRef == "" {
		return c.JSON(fiber.Map{"ok": true, "logs": []string{}})
	}

	text, err := dockerapi.FetchContainerLogsText(chkCtx, logRef, tailLines, since)
	if err != nil {
		return c.Status(500).JSON(fiber.Map{"ok": false, "error": err.Error()})
	}

	lines := strings.Split(text, "\n")
	res := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			res = append(res, l)
		}
	}
	return c.JSON(fiber.Map{"ok": true, "logs": res, "container": logRef})
}

func (p *Panel) streamPHPErrorLogWS(c *fws.Conn, site db.PHPSite, tailStr string, follow bool) {
	n, _ := strconv.Atoi(tailStr)
	if n < 10 {
		n = 100
	}
	var writeMu sync.Mutex
	writeText := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return c.WriteMessage(websocket.TextMessage, b)
	}

	path := filepath.Join(p.PHP.SitePath(site.AppID), "logs", "php-error.log")
	initial := tailFile(path, n)
	if initial != "" {
		_ = writeText([]byte(initial + "\n"))
	}
	if !follow {
		_ = c.Close()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer c.Close()

	// Drain control/close frames so client disconnect unblocks tailing promptly.
	go func() {
		defer cancel()
		for {
			if _, _, rerr := c.ReadMessage(); rerr != nil {
				return
			}
		}
	}()

	var lastOffset int64
	if fi, err := os.Stat(path); err == nil {
		lastOffset = fi.Size()
	}

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	pingTicker := time.NewTicker(30 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pingTicker.C:
			writeMu.Lock()
			perr := c.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			writeMu.Unlock()
			if perr != nil {
				return
			}
		case <-ticker.C:
			fi, err := os.Stat(path)
			if err != nil {
				continue
			}
			curSize := fi.Size()
			if curSize < lastOffset {
				lastOffset = 0
			}
			if curSize > lastOffset {
				f, err := os.Open(path)
				if err == nil {
					diffBytes := make([]byte, curSize-lastOffset)
					nRead, rerr := f.ReadAt(diffBytes, lastOffset)
					f.Close()
					if nRead > 0 && (rerr == nil || rerr == io.EOF) {
						lastOffset += int64(nRead)
						if err := writeText(diffBytes[:nRead]); err != nil {
							return
						}
					}
				}
			}
		}
	}
}
