package edge

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"
)

const (
	defaultDebounceDelay        = 3 * time.Second
	defaultMinApplyInterval     = 5 * time.Second
	defaultStatusInterval       = 60 * time.Second
	defaultPendingProbeInt      = 2 * time.Minute
	defaultActiveProbeInt       = 6 * time.Hour
	defaultPeriodicReconcileInt = 10 * time.Minute
	defaultCFRefreshInt         = 24 * time.Hour
)

// DaemonOptions configures a running nd-edge daemon instance.
type DaemonOptions struct {
	Paths            Paths
	EdgeVersion      string
	CaddyVersion     string
	Engine           Engine
	Caddy            CaddyRunner
	Systemd          SystemdRunner
	DNSResolver      DNSResolver
	CertProbe        *CertProbe
	HTTPClient       *http.Client
	Logger           *log.Logger
	DebounceDelay    time.Duration
	MinApplyInterval time.Duration
	StatusInterval   time.Duration
}

// Daemon coordinates independent per-panel pollers, debounced reconciliation,
// periodic cert probes, Cloudflare IP refreshes, and per-panel status reporting (§3.2).
type Daemon struct {
	opts       DaemonOptions
	cfg        *Config
	engine     Engine
	cfIPs      *CFIPStore
	dnsGate    *DNSGate
	applier    *Applier
	probe      *CertProbe
	reconciler *Reconciler

	mu            sync.Mutex
	panelStates   map[string]*PanelState
	claims        *ClaimsStore
	meta          *ApplyMeta
	clients       map[string]*PanelClient
	runCtx        context.Context
	pollerCancels map[string]context.CancelFunc
	pollerWG      sync.WaitGroup
	startedAt     time.Time
	lastCaddyOK   bool
	lastCaddyEr   string

	reconcileCh chan bool // value = force
	statusCh    chan struct{}
}

// NewDaemon initializes daemon state from disk, holding the flock until Close
// or returning ErrLockHeld / *CorruptFileError on invalid startup state.
func NewDaemon(opts DaemonOptions) (*Daemon, *FileLock, error) {
	if opts.Logger == nil {
		opts.Logger = log.New(os.Stderr, "[nd-edge] ", log.LstdFlags)
	}
	if opts.DebounceDelay <= 0 {
		opts.DebounceDelay = defaultDebounceDelay
	}
	if opts.MinApplyInterval <= 0 {
		opts.MinApplyInterval = defaultMinApplyInterval
	}
	if opts.StatusInterval <= 0 {
		opts.StatusInterval = defaultStatusInterval
	}

	lock, err := AcquireLock(opts.Paths.LockFile)
	if err != nil {
		return nil, nil, err
	}
	if pidErr := WritePIDFile(opts.Paths.PIDFile); pidErr != nil {
		opts.Logger.Printf("warning: write pid file: %v", pidErr)
	}

	// E-STATE-3: corrupt config.json refuses to apply and never modifies Caddy files.
	cfg, err := LoadConfig(opts.Paths.ConfigFile)
	if err != nil {
		_ = lock.Release()
		return nil, nil, err
	}

	now := time.Now().UTC()
	panelStates := make(map[string]*PanelState, len(cfg.Panels))
	for _, p := range cfg.Panels {
		st, stErr := LoadPanelState(opts.Paths.StateFile(p.PanelID), p.PanelID, p.PanelName, now)
		if stErr != nil {
			// E-STATE-1: corrupt panel state quarantined; keep Caddy files, refetch on poll.
			opts.Logger.Printf("warning: %v", stErr)
		}
		panelStates[p.PanelID] = st
	}

	eng := opts.Engine
	if eng == nil {
		eng, err = NewEngineForPaths(cfg.EngineName(), opts.Paths, cfg, opts.Caddy)
		if err != nil {
			_ = lock.Release()
			return nil, nil, err
		}
	}
	ep := eng.Paths()

	panelsDir, _ := ReadDirLink(ep.PanelsLink)
	claims, clErr := LoadClaims(opts.Paths.ClaimsFile, panelsDir, now)
	if clErr != nil {
		// E-STATE-2: corrupt claims rebuilt from rendered proxy files.
		opts.Logger.Printf("warning: %v", clErr)
	}

	meta, metaErr := LoadApplyMeta(opts.Paths.ApplyMeta)
	if metaErr != nil {
		opts.Logger.Printf("warning: %v", metaErr)
	}

	cfIPs := LoadOrInitCFIPStore(opts.Paths.CFIPsFile)
	dnsGate := NewDNSGate(DNSGateOptions{
		Resolver:  opts.DNSResolver,
		CFIPs:     cfIPs,
		CachePath: opts.Paths.DNSCacheFile,
		ACMEEmail: cfg.ACMEEmail,
		Off:       cfg.DNSGateOff,
	})
	var applier *Applier
	if eng.Name() == EngineCaddy && opts.Caddy != nil {
		applier = NewApplier(opts.Paths, opts.Caddy)
	} else {
		applier = NewApplierForEngine(opts.Paths, eng)
	}
	probe := opts.CertProbe
	if probe == nil {
		probe = NewCertProbe(ep.CertsDir, opts.Systemd)
		probe.ManualCertsDir = ep.ManualCertsDir
		if eng.Name() == EngineAngie {
			probe.AngieErrorLogPath = DefaultAngieErrorLog
		} else if eng.Name() == EngineFerron {
			probe.RenewWarnWindow = DefaultFerronRenewWindow
		}
	}
	reconciler := NewReconcilerWithEngine(opts.Paths, eng, dnsGate, applier, probe, opts.Systemd, cfIPs)

	d := &Daemon{
		opts:        opts,
		cfg:         cfg,
		engine:      eng,
		cfIPs:       cfIPs,
		dnsGate:     dnsGate,
		applier:     applier,
		probe:       probe,
		reconciler:  reconciler,
		panelStates: panelStates,
		claims:      claims,
		meta:        meta,
		clients:       make(map[string]*PanelClient, len(cfg.Panels)),
		pollerCancels: make(map[string]context.CancelFunc),
		startedAt:     now,
		lastCaddyOK: true,
		reconcileCh: make(chan bool, 16),
		statusCh:    make(chan struct{}, 8),
	}
	d.rebuildClientsLocked()
	return d, lock, nil
}

func (d *Daemon) rebuildClientsLocked() {
	shieldIPs := collectShieldIPs(d.cfg, d.panelStates)
	for _, p := range d.cfg.Panels {
		var originIPs []netip.Addr
		if st := d.panelStates[p.PanelID]; st != nil && st.LastGood != nil {
			originIPs = ParseIPStrings(st.LastGood.Origin.IPs)
		}
		d.clients[p.PanelID] = NewPanelClient(p, shieldIPs, originIPs)
	}
}

// TriggerSync requests an immediate reconciliation pass (used by SIGHUP / `nd edge sync`).
func (d *Daemon) TriggerSync(force bool) {
	select {
	case d.reconcileCh <- force:
	default:
	}
}

// ReloadConfig re-reads config.json (e.g. on SIGHUP after CLI mutation) and triggers sync.
func (d *Daemon) ReloadConfig() error {
	cfg, err := LoadConfig(d.opts.Paths.ConfigFile)
	if err != nil {
		return err
	}
	d.mu.Lock()
	now := time.Now().UTC()
	d.cfg = cfg
	d.dnsGate.SetOff(cfg.DNSGateOff)
	if d.opts.Engine == nil && (d.engine == nil || d.engine.Name() != cfg.EngineName()) {
		if newEng, engErr := NewEngineForPaths(cfg.EngineName(), d.opts.Paths, cfg, d.opts.Caddy); engErr == nil {
			d.engine = newEng
			if newEng.Name() == EngineCaddy && d.opts.Caddy != nil {
				d.applier = NewApplier(d.opts.Paths, d.opts.Caddy)
			} else {
				d.applier = NewApplierForEngine(d.opts.Paths, newEng)
			}
			if d.opts.CertProbe == nil {
				d.probe = NewCertProbe(newEng.Paths().CertsDir, d.opts.Systemd)
				d.probe.ManualCertsDir = newEng.Paths().ManualCertsDir
				if newEng.Name() == EngineAngie {
					d.probe.AngieErrorLogPath = DefaultAngieErrorLog
				} else if newEng.Name() == EngineFerron {
					d.probe.RenewWarnWindow = DefaultFerronRenewWindow
				}
			}
			d.reconciler = NewReconcilerWithEngine(d.opts.Paths, newEng, d.dnsGate, d.applier, d.probe, d.opts.Systemd, d.cfIPs)
		}
	}
	newStates := make(map[string]*PanelState, len(cfg.Panels))
	for _, p := range cfg.Panels {
		if existing, ok := d.panelStates[p.PanelID]; ok {
			newStates[p.PanelID] = existing
		} else {
			st, _ := LoadPanelState(d.opts.Paths.StateFile(p.PanelID), p.PanelID, p.PanelName, now)
			newStates[p.PanelID] = st
		}
	}
	d.panelStates = newStates
	d.rebuildClientsLocked()
	d.syncPollersLocked()
	d.mu.Unlock()
	d.TriggerSync(false)
	return nil
}

func (d *Daemon) syncPollersLocked() {
	if d.runCtx == nil || d.runCtx.Err() != nil {
		return
	}
	if d.pollerCancels == nil {
		d.pollerCancels = make(map[string]context.CancelFunc)
	}
	active := make(map[string]PanelConfig, len(d.cfg.Panels))
	for _, p := range d.cfg.Panels {
		active[p.PanelID] = p
	}
	// Stop pollers for removed panels.
	for id, cancel := range d.pollerCancels {
		if _, ok := active[id]; !ok {
			cancel()
			delete(d.pollerCancels, id)
		}
	}
	// Spawn pollers for newly added panels (fixes runtime add-panel via SIGHUP).
	for id, panel := range active {
		if _, exists := d.pollerCancels[id]; exists {
			continue
		}
		pctx, cancel := context.WithCancel(d.runCtx)
		d.pollerCancels[id] = cancel
		p := panel
		d.pollerWG.Add(1)
		go func() {
			defer d.pollerWG.Done()
			d.runPanelPoller(pctx, p)
		}()
	}
}

// Run starts all daemon loops and blocks until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	var wg sync.WaitGroup

	// Initial proxy service status check on boot.
	if d.opts.Systemd != nil {
		unit := "caddy.service"
		if d.engine != nil && d.engine.Paths().ServiceUnit != "" {
			unit = d.engine.Paths().ServiceUnit
		}
		active, detail, _ := d.opts.Systemd.IsActive(ctx, unit)
		d.mu.Lock()
		d.lastCaddyOK = active
		d.lastCaddyEr = detail
		d.mu.Unlock()
	} else if d.engine != nil && d.engine.Name() != EngineCaddy {
		err := d.engine.Runner().CheckAlive(ctx)
		d.mu.Lock()
		d.lastCaddyOK = err == nil
		if err != nil {
			d.lastCaddyEr = err.Error()
		} else {
			d.lastCaddyEr = ""
		}
		d.mu.Unlock()
	}

	// Independent goroutine per panel (§3.2, E-API-15), kept in sync across
	// SIGHUP reloads and panel releases.
	d.mu.Lock()
	d.runCtx = ctx
	d.syncPollersLocked()
	d.mu.Unlock()

	// Trigger an immediate reconcile at startup so upgrades apply fixes right away (H9).
	d.TriggerSync(false)

	// Single debounced reconciler goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runReconcilerLoop(ctx)
	}()

	// Status loop (60s + after apply).
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runStatusLoop(ctx)
	}()

	// Cert probe loop (2m for pending, 6h for active).
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runProbeLoop(ctx)
	}()

	// Daily Cloudflare IP refresh loop.
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runCFIPsLoop(ctx)
	}()

	// Periodic reconcile loop (10m) so background ACME completions and
	// manual cert replacements are picked up without waiting for route edits.
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.runPeriodicReconcileLoop(ctx)
	}()

	<-ctx.Done()
	d.mu.Lock()
	for id, cancel := range d.pollerCancels {
		cancel()
		delete(d.pollerCancels, id)
	}
	d.mu.Unlock()
	d.pollerWG.Wait()
	wg.Wait()
	return nil
}

func (d *Daemon) runPanelPoller(ctx context.Context, panel PanelConfig) {
	consecutiveErrs := 0
	for {
		d.mu.Lock()
		st := d.panelStates[panel.PanelID]
		client := d.clients[panel.PanelID]
		shieldHost := d.cfg.ShieldHostname
		d.mu.Unlock()

		if st != nil && client != nil {
			d.mu.Lock()
			pollCopy := *st
			d.mu.Unlock()

			out := PollPanelOnce(ctx, client, &pollCopy, shieldHost, false, time.Now().UTC())
			d.mu.Lock()
			releasedCurrent := false
			if d.panelStates[panel.PanelID] == st {
				st.LastSyncAttemptAt = pollCopy.LastSyncAttemptAt
				st.LastSyncOKAt = pollCopy.LastSyncOKAt
				if !out.SnapshotUpdated && !out.PanelReleased && out.Err == nil && pollCopy.SyncState == SyncStateOK && d.meta != nil {
					if reason, iso := d.meta.IsolatedPanelReasons[panel.PanelID]; iso && reason != "" {
						st.SyncState = SyncStateError
						st.LastError = "proxy validate failed for panel: " + reason
					} else {
						st.SyncState = pollCopy.SyncState
						st.LastError = pollCopy.LastError
					}
				} else {
					st.SyncState = pollCopy.SyncState
					st.LastError = pollCopy.LastError
				}
				st.Consecutive410Count = pollCopy.Consecutive410Count
				st.First410At = pollCopy.First410At
				st.PendingSnapshot = pollCopy.PendingSnapshot
				st.PendingETag = pollCopy.PendingETag
				st.PendingCount = pollCopy.PendingCount
				st.PendingFirstSeen = pollCopy.PendingFirstSeen
				st.LastGood = pollCopy.LastGood
				st.LastGoodETag = pollCopy.LastGoodETag
				if err := SavePanelState(d.opts.Paths.StateFile(panel.PanelID), st); err != nil {
					d.opts.Logger.Printf("warning: save panel state %s: %v", panel.PanelID, err)
				}
				if out.SnapshotUpdated {
					d.rebuildClientsLocked()
				}
				if out.PanelReleased {
					// M4: release under the same pointer check so a late 410 from a
					// superseded poller cannot wipe a freshly re-enrolled panel.
					d.releasePanelLocked(panel.PanelID)
					releasedCurrent = true
				}
			}
			syncState := st.SyncState
			d.mu.Unlock()

			if out.Err != nil {
				consecutiveErrs++
				d.opts.Logger.Printf("panel %s poll: %v", panel.PanelName, out.Err)
			} else {
				consecutiveErrs = 0
			}
			if out.SnapshotUpdated || releasedCurrent {
				d.TriggerSync(false)
			}

			delay := NextPollDelay(panel.PollIntervalSec, consecutiveErrs, syncState)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
		} else {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(panel.PollIntervalSec) * time.Second):
			}
		}
	}
}

func (d *Daemon) handlePanelReleased(panelID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.releasePanelLocked(panelID)
}

func (d *Daemon) releasePanelLocked(panelID string) {
	d.claims.ReleasePanelClaims(panelID)
	d.cfg.RemovePanel(panelID)
	if cancel, ok := d.pollerCancels[panelID]; ok {
		cancel()
		delete(d.pollerCancels, panelID)
	}
	delete(d.panelStates, panelID)
	delete(d.clients, panelID)
	if err := SaveConfig(d.opts.Paths.ConfigFile, d.cfg); err != nil {
		d.opts.Logger.Printf("warning: save config after panel release %s: %v", panelID, err)
	}
	if err := SaveClaims(d.opts.Paths.ClaimsFile, d.claims); err != nil {
		d.opts.Logger.Printf("warning: save claims after panel release %s: %v", panelID, err)
	}
	if err := os.Remove(d.opts.Paths.StateFile(panelID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.opts.Logger.Printf("warning: remove state file for released panel %s: %v", panelID, err)
	}
}

func (d *Daemon) runReconcilerLoop(ctx context.Context) {
	var lastApply time.Time
	var pendingForce bool
	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time

	execute := func() {
		if !lastApply.IsZero() {
			since := time.Since(lastApply)
			if since < d.opts.MinApplyInterval {
				wait := d.opts.MinApplyInterval - since
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
		}

		d.mu.Lock()
		force := pendingForce
		pendingForce = false
		out, err := d.reconciler.ReconcileOnce(ctx, d.cfg, d.panelStates, d.claims, d.meta, force, false, time.Now().UTC())
		lastApply = time.Now()
		d.lastCaddyOK = out.CaddyRunning
		d.lastCaddyEr = out.CaddyStatusError
		d.mu.Unlock()

		if err != nil {
			d.opts.Logger.Printf("reconcile error: %v", err)
		} else if out.Applied {
			d.opts.Logger.Printf("applied generation %d (reload=%s)", out.Generation, out.ReloadDuration)
			if out.SlowReloadWarn {
				d.opts.Logger.Printf("warning: caddy reload took %s (>10s)", out.ReloadDuration)
			}
			// Probe hosts immediately after apply so broken TLS is surfaced right away
			// rather than staying falsely active until the 6h active probe cycle.
			d.probeHosts(ctx, true)
			select {
			case d.statusCh <- struct{}{}:
			default:
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			if debounceTimer != nil {
				debounceTimer.Stop()
			}
			return
		case force := <-d.reconcileCh:
			if force {
				pendingForce = true
			}
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(d.opts.DebounceDelay)
				debounceCh = debounceTimer.C
			} else {
				if !debounceTimer.Stop() {
					select {
					case <-debounceTimer.C:
					default:
					}
				}
				debounceTimer.Reset(d.opts.DebounceDelay)
			}
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			execute()
		}
	}
}

func (d *Daemon) runStatusLoop(ctx context.Context) {
	ticker := time.NewTicker(d.opts.StatusInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.pushAllStatuses(ctx)
		case <-d.statusCh:
			d.pushAllStatuses(ctx)
		}
	}
}

func (d *Daemon) pushAllStatuses(ctx context.Context) {
	d.mu.Lock()
	cfg := d.cfg
	eng := d.engine
	meta := d.meta
	caddyOK := d.lastCaddyOK
	caddyErr := d.lastCaddyEr
	panels := append([]PanelConfig(nil), cfg.Panels...)
	d.mu.Unlock()

	proxyVersion := d.opts.CaddyVersion
	if eng != nil && (proxyVersion == "" || eng.Name() != EngineCaddy) {
		if v, err := eng.Runner().Version(ctx); err == nil && v != "" {
			proxyVersion = v
		}
	}
	if d.opts.Systemd == nil && eng != nil && eng.Name() != EngineCaddy {
		if err := eng.Runner().CheckAlive(ctx); err != nil {
			caddyOK = false
			caddyErr = err.Error()
		} else {
			caddyOK = true
			caddyErr = ""
		}
	}

	uptime := int64(time.Since(d.startedAt).Seconds())
	for _, p := range panels {
		d.mu.Lock()
		st := d.panelStates[p.PanelID]
		client := d.clients[p.PanelID]
		doc := BuildStatusForPanel(cfg, st, meta, d.opts.EdgeVersion, proxyVersion, caddyOK, caddyErr, uptime, 0, d.opts.Paths)
		d.mu.Unlock()

		if client == nil {
			continue
		}
		if err := client.PostStatus(ctx, doc); err != nil && !errors.Is(err, context.Canceled) {
			d.opts.Logger.Printf("status post to %s failed: %v", p.PanelName, err)
		}
	}
}

func (d *Daemon) runProbeLoop(ctx context.Context) {
	pendingTicker := time.NewTicker(defaultPendingProbeInt)
	activeTicker := time.NewTicker(defaultActiveProbeInt)
	defer pendingTicker.Stop()
	defer activeTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pendingTicker.C:
			d.probeHosts(ctx, false)
		case <-activeTicker.C:
			d.probeHosts(ctx, true)
		}
	}
}

func (d *Daemon) probeHosts(ctx context.Context, includeActive bool) {
	if d.probe == nil || ctx.Err() != nil {
		return
	}
	now := time.Now().UTC()

	type probeTarget struct {
		panelID     string
		stPtr       *PanelState
		host        string
		hasDrift    bool
		driftDetail string
		caMissing   bool
	}

	// Phase 1: snapshot live targets under lock so TLS dials & log scans never block d.mu.
	d.mu.Lock()
	var targets []probeTarget
	for _, p := range d.cfg.Panels {
		st := d.panelStates[p.PanelID]
		if st == nil {
			continue
		}
		caMissing := st.LastGood != nil && st.LastGood.Origin.CAStatus == CAStatusMissing
		for h, hs := range st.HostStates {
			switch hs.State {
			case StateIssuing, StateCertError:
				targets = append(targets, probeTarget{panelID: p.PanelID, stPtr: st, host: h, caMissing: caMissing})
			case StateActive, StateDNSDrift:
				if includeActive {
					hasDrift := hs.State == StateDNSDrift
					driftDetail := ""
					if hasDrift {
						driftDetail = hs.Detail
					}
					targets = append(targets, probeTarget{panelID: p.PanelID, stPtr: st, host: h, hasDrift: hasDrift, driftDetail: driftDetail, caMissing: caMissing})
				}
			}
		}
	}
	probe := d.probe
	d.mu.Unlock()

	if len(targets) == 0 {
		return
	}

	// Phase 2: probe each target unlocked using a scratch PanelState copy, skipping cancelled ctx.
	type probeOutcome struct {
		target      probeTarget
		hs          HostStatus
		firstIssued time.Time
		clearFirst  bool
	}
	results := make([]probeOutcome, 0, len(targets))
	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		scratch := NewPanelState(t.panelID, "")
		d.mu.Lock()
		if cur := d.panelStates[t.panelID]; cur == t.stPtr {
			if first, ok := cur.HostFirstIssuing[t.host]; ok {
				scratch.HostFirstIssuing[t.host] = first
			}
		}
		d.mu.Unlock()

		hs := probe.UpdateHostStatusFromProbe(ctx, scratch, t.host, t.hasDrift, t.driftDetail, t.caMissing, now)
		if ctx.Err() != nil {
			return
		}
		first, stillIssuing := scratch.HostFirstIssuing[t.host]
		results = append(results, probeOutcome{
			target:      t,
			hs:          hs,
			firstIssued: first,
			clearFirst:  !stillIssuing,
		})
	}

	// Phase 3: write back only results for panels & hosts that still exist.
	touchedPanels := make(map[string]*PanelState)
	d.mu.Lock()
	for _, r := range results {
		cur := d.panelStates[r.target.panelID]
		if cur == nil || cur != r.target.stPtr {
			continue
		}
		prevHS, exists := cur.HostStates[r.target.host]
		if !exists {
			continue
		}
		// Avoid overwriting newer non-probe states (e.g. held_mass_delete, conflict,
		// pending_dns) recorded while the TLS dial was running.
		switch prevHS.State {
		case StateActive, StateIssuing, StateCertError, StateDNSDrift:
		default:
			continue
		}
		cur.HostStates[r.target.host] = r.hs
		if r.clearFirst {
			delete(cur.HostFirstIssuing, r.target.host)
		} else {
			cur.HostFirstIssuing[r.target.host] = r.firstIssued
		}
		touchedPanels[r.target.panelID] = cur
	}
	for id, st := range touchedPanels {
		_ = SavePanelState(d.opts.Paths.StateFile(id), st)
	}
	d.mu.Unlock()

	if len(touchedPanels) > 0 {
		select {
		case d.statusCh <- struct{}{}:
		default:
		}
	}
}

func (d *Daemon) runCFIPsLoop(ctx context.Context) {
	ticker := time.NewTicker(defaultCFRefreshInt)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := d.cfIPs.Refresh(ctx, d.opts.HTTPClient, d.opts.Paths.CFIPsFile, "", ""); err != nil {
				d.opts.Logger.Printf("cf-ips refresh failed: %v", err)
			} else {
				d.TriggerSync(false)
			}
		}
	}
}

func (d *Daemon) runPeriodicReconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(defaultPeriodicReconcileInt)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.TriggerSync(false)
		}
	}
}

// ReconcileNow exposes an explicit synchronous reconciliation step for CLI / tests.
func (d *Daemon) ReconcileNow(ctx context.Context, force bool, probeCerts bool) (ReconcileOutcome, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out, err := d.reconciler.ReconcileOnce(ctx, d.cfg, d.panelStates, d.claims, d.meta, force, probeCerts, time.Now().UTC())
	d.lastCaddyOK = out.CaddyRunning
	d.lastCaddyEr = out.CaddyStatusError
	return out, err
}

// SnapshotPanelStates returns a copy of current panel states for CLI status rendering.
func (d *Daemon) SnapshotPanelStates() (*Config, map[string]*PanelState, *ApplyMeta) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cfgCopy := *d.cfg
	cfgCopy.Panels = append([]PanelConfig(nil), d.cfg.Panels...)
	statesCopy := make(map[string]*PanelState, len(d.panelStates))
	for k, v := range d.panelStates {
		cp := *v
		statesCopy[k] = &cp
	}
	metaCopy := *d.meta
	return &cfgCopy, statesCopy, &metaCopy
}
