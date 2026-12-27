package edge

import (
	"context"
	"crypto/x509"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestV2914ExpiredAndUntrustedStaticCertRetainedWithEmptyACME(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)

	// Expired cert (C1): must stay static + acme when ACME store is empty.
	expCert, expKey := generateTestLeafCertAndKey(t, []string{"expired.example.com"}, now.Add(-90*24*time.Hour), now.Add(-time.Hour))
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "expired.example.com.crt"), expCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "expired.example.com.key"), expKey, 0o600)

	// Leaf-only / Origin-CA-like cert with 10d left and nil root pool (C2).
	originCert, originKey := generateTestLeafCertAndKey(t, []string{"origin.example.com"}, now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "origin.example.com.crt"), originCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "origin.example.com.key"), originKey, 0o600)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)
	// Deliberately leave manualCertRoots == nil (production behavior).

	conf, err := eng.RenderPanel(RenderPanelInput{
		PanelID:   "1b8e1a3e-71ad-4ae4-b204-c839db7f70c2",
		PanelName: "panel.gcloud.lol",
		ETag:      "etag-c1-c2",
		OriginIPs: []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		CAStatus:  CAStatusOK,
		Routes: []EdgeRoute{
			{ID: "dom_1", Hosts: []string{"expired.example.com"}},
			{ID: "dom_2", Hosts: []string{"origin.example.com"}},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel: %v", err)
	}
	if !strings.Contains(conf, "expired.example.com.crt") {
		t.Fatalf("C1: expected expired static cert retained while ACME store is empty:\n%s", conf)
	}
	if !strings.Contains(conf, "origin.example.com.crt") {
		t.Fatalf("C2: expected untrusted/Origin-CA static cert retained at 10d left:\n%s", conf)
	}
	if strings.Contains(conf, "$acme_cert_") {
		t.Fatalf("must never switch to empty $acme_cert_* store:\n%s", conf)
	}
}

func TestV2914ApexWithCertAndWWWithout(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)

	apexCert, apexKey := generateTestLeafCertAndKey(t, []string{"emwbd.site"}, now.Add(-60*24*time.Hour), now.Add(15*24*time.Hour))
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "emwbd.site.crt"), apexCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "emwbd.site.key"), apexKey, 0o600)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)

	panelID := "1b8e1a3e-71ad-4ae4-b204-c839db7f70c2"
	baseID := angieRouteIdent(panelID, "dom_19")
	conf, err := eng.RenderPanel(RenderPanelInput{
		PanelID:   panelID,
		PanelName: "panel.gcloud.lol",
		ETag:      "etag-c3",
		OriginIPs: []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		CAStatus:  CAStatusOK,
		Routes: []EdgeRoute{
			{ID: "dom_19", Hosts: []string{"emwbd.site", "www.emwbd.site"}},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel: %v", err)
	}
	if got := strings.Count(conf, "acme_client "+baseID+" "); got != 1 {
		t.Fatalf("expected exactly 1 acme_client, got %d:\n%s", got, conf)
	}
	if !strings.Contains(conf, "emwbd.site.crt") {
		t.Fatalf("apex must keep serving its static cert:\n%s", conf)
	}
	if !strings.Contains(conf, "$acme_cert_"+baseID) {
		t.Fatalf("www without any cert should use $acme_cert_%s:\n%s", baseID, conf)
	}
}

func TestV2914ManualLegacyZeroStoreKeptOnUpgrade(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	_ = os.MkdirAll(ep.CertsDir, 0o700)

	entry := ManualDomainEntry{
		ID:        "m_951623a26f8b",
		Domain:    "shop.example.com",
		TLS:       ManualTLSAuto,
		Enabled:   true,
		Upstreams: []ManualUpstream{{Scheme: "http", Host: "10.0.0.5", Port: 80}},
	}
	legacyID := "nd_951623a26f8b_0"
	legacyDir := filepath.Join(ep.CertsDir, legacyID)
	_ = os.MkdirAll(legacyDir, 0o700)
	certPEM, keyPEM := generateTestLeafCertAndKey(t, []string{"shop.example.com"}, now.Add(-10*24*time.Hour), now.Add(80*24*time.Hour))
	_ = os.WriteFile(filepath.Join(legacyDir, "certificate.pem"), certPEM, 0o640)
	_ = os.WriteFile(filepath.Join(legacyDir, "private.key"), keyPEM, 0o600)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)

	res, err := eng.RenderManual([]ManualDomainEntry{entry}, ManualRenderOptions{Now: now, CertsDir: ep.CertsDir, ManualCertsDir: ep.ManualCertsDir})
	if err != nil {
		t.Fatalf("RenderManual: %v", err)
	}
	if !strings.Contains(res.Content, "acme_client "+legacyID+" ") || !strings.Contains(res.Content, "$acme_cert_"+legacyID) {
		t.Fatalf("H7: expected valid cert in legacy _0 store to be reused, got:\n%s", res.Content)
	}
}

func TestV2914IsolatedPanelNoReloadStormMiddleOffenderAndCertFixUnblocks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	paths := NewPaths(root)
	ep := paths.EnginePathsFor(EngineAngie)

	var reloads int
	failMode := false
	runner := &AngieRunner{
		MainConfig:  ep.MainConfig,
		ServiceUnit: DefaultAngieServiceUnit,
		lookPath:    func(string) (string, error) { return "", errors.New("no systemctl") },
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "angie" && len(args) >= 3 && args[0] == "-t" {
				raw, _ := os.ReadFile(args[2])
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.Contains(line, ".panels.validate.") {
						glob := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "include "), ";"))
						dir := filepath.Dir(filepath.FromSlash(glob))
						if _, err := os.Stat(filepath.Join(dir, "panel-b.conf")); err == nil {
							return []byte("angie: [emerg] invalid directive in " + filepath.Join(dir, "panel-b.conf") + ":12"), errors.New("exit 1")
						}
						if failMode {
							return []byte("angie: [emerg] broken cert"), errors.New("exit 1")
						}
					}
				}
				return []byte("syntax is ok"), nil
			}
			if name == "angie" && len(args) >= 2 && args[0] == "-s" && args[1] == "reload" {
				reloads++
				return nil, nil
			}
			return nil, nil
		},
	}

	eng := NewAngieEngine(ep, runner)
	applier := NewApplierForEngine(paths, eng)
	meta := &ApplyMeta{}

	certPath := filepath.Join(ep.ManualCertsDir, "a.crt")
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)
	_ = os.WriteFile(certPath, []byte("cert-v1"), 0o644)

	in := ApplyInput{
		CaddyGroup:  "angie",
		GlobalFiles: map[string]string{ep.MainConfig: eng.RenderMainConfig(ep.GlobalFile, ep.CommonFile, ep.UserDir, ep.PanelsLink), ep.GlobalFile: "# global\n"},
		CommonFiles: map[string]string{ep.CommonFile: "# common\n"},
		Panels: []PanelRenderArtifact{
			{PanelID: "panel-a", CaddyBytes: []byte("server {\n\tssl_certificate " + certPath + ";\n}\n"), Changed: false},
			{PanelID: "panel-b", CaddyBytes: []byte("bad\n"), Changed: false},
			{PanelID: "panel-c", CaddyBytes: []byte("server { server_name c.example.com; }\n"), Changed: true},
		},
	}

	// H2: middle panel-b must be isolated while panel-a and panel-c are kept.
	res, err := applier.Apply(ctx, in, meta, now)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Applied || reloads != 1 {
		t.Fatalf("expected 1 reload, got applied=%v reloads=%d", res.Applied, reloads)
	}
	if _, isoB := res.IsolatedPanels["panel-b"]; !isoB {
		t.Fatalf("H2: expected panel-b isolated, got %+v", res.IsolatedPanels)
	}
	if _, isoC := res.IsolatedPanels["panel-c"]; isoC {
		t.Fatalf("H2: innocent neighbor panel-c must NOT be isolated, got %+v", res.IsolatedPanels)
	}

	// H1: 5 idle ticks with unchanged isolated panel-b must produce ZERO reloads.
	for i := 0; i < 5; i++ {
		r, err := applier.Apply(ctx, in, meta, now.Add(time.Duration(i+1)*10*time.Minute))
		if err != nil {
			t.Fatalf("idle tick %d error: %v", i, err)
		}
		if !r.NoOp {
			t.Fatalf("H1: idle tick %d should be NoOp, got %+v", i, r)
		}
	}
	if reloads != 1 {
		t.Fatalf("H1: expected no extra reloads on idle ticks, got %d", reloads)
	}

	// H3: two failures enter backoff, NOT permanent pause; fixing cert unblocks immediately.
	failMode = true
	inSingle := ApplyInput{
		CaddyGroup:  "angie",
		GlobalFiles: in.GlobalFiles,
		CommonFiles: in.CommonFiles,
		Panels:      []PanelRenderArtifact{{PanelID: "panel-a", CaddyBytes: []byte("server {\n\tssl_certificate " + certPath + ";\n}\n"), Changed: true}},
	}
	_, err1 := applier.Apply(ctx, inSingle, meta, now)
	_, err2 := applier.Apply(ctx, inSingle, meta, now.Add(2*time.Minute))
	if err1 == nil || err2 == nil {
		t.Fatalf("expected both failing applies to return error")
	}
	// Replace cert file at same path -> failure key changes -> immediately unblocks even before NextRetryAt!
	failMode = false
	_ = os.WriteFile(certPath, []byte("cert-v2"), 0o644)
	resFixed, errFixed := applier.Apply(ctx, inSingle, meta, now.Add(2*time.Minute+5*time.Second))
	if errFixed != nil || !resFixed.Applied {
		t.Fatalf("H3: fixing cert should unblock apply immediately, got res=%+v err=%v", resFixed, errFixed)
	}
}

func TestV2914ProbeHostsCancelledDoesNotMutateAndFerronWindow(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	paths := NewPaths(root)
	_ = os.MkdirAll(paths.StateDir, 0o750)
	_ = os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o750)

	cfg := &Config{
		EdgeID:      "edge-test-1",
		ProxyEngine: EngineAngie,
		Panels:      []PanelConfig{{PanelID: "p1", PanelName: "panel-1", PollIntervalSec: 30}},
	}
	_ = SaveConfig(paths.ConfigFile, cfg)
	st := NewPanelState("p1", "panel-1")
	st.HostStates["live.example.com"] = HostStatus{Host: "live.example.com", State: StateActive}
	_ = SavePanelState(paths.StateFile("p1"), st)

	d, lock, err := NewDaemon(DaemonOptions{Paths: paths, Engine: NewAngieEngine(paths.EnginePathsFor(EngineAngie), nil)})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	defer func() { _ = lock.Release() }()

	// Cancelled ctx must leave active host untouched.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.probeHosts(cctx, true)
	if got := d.panelStates["p1"].HostStates["live.example.com"].State; got != StateActive {
		t.Fatalf("expected active host preserved on cancelled probe, got %q", got)
	}

	// H8: Ferron default renewal window is 7 days (10d cert stays manual, redirect reuses cert).
	fep := NewFerronEnginePaths(root)
	_ = os.MkdirAll(fep.ManualCertsDir, 0o750)
	cert10d, key10d := generateTestLeafCertAndKey(t, []string{"f.example.com"}, now.Add(-80*24*time.Hour), now.Add(10*24*time.Hour))
	_ = os.WriteFile(filepath.Join(fep.ManualCertsDir, "f.example.com.crt"), cert10d, 0o644)
	_ = os.WriteFile(filepath.Join(fep.ManualCertsDir, "f.example.com.key"), key10d, 0o600)
	redirCert, redirKey := generateTestLeafCertAndKey(t, []string{"www.f.example.com"}, now.Add(-10*24*time.Hour), now.Add(80*24*time.Hour))
	_ = os.WriteFile(filepath.Join(fep.ManualCertsDir, "www.f.example.com.crt"), redirCert, 0o644)
	_ = os.WriteFile(filepath.Join(fep.ManualCertsDir, "www.f.example.com.key"), redirKey, 0o600)

	ferronEng := NewFerronEngine(fep, nil)
	ferronEng.SetManualCertClock(func() time.Time { return now }, DefaultFerronRenewWindow)
	fres, err := ferronEng.RenderManual([]ManualDomainEntry{{
		ID:          "m_ferron1",
		Domain:      "f.example.com",
		WWW:         true,
		RedirectWWW: "to-apex",
		TLS:         ManualTLSAuto,
		Enabled:     true,
		Upstreams:   []ManualUpstream{{Scheme: "http", Host: "10.0.0.1", Port: 80}},
	}}, ManualRenderOptions{Now: now, CertsDir: fep.CertsDir, ManualCertsDir: fep.ManualCertsDir})
	if err != nil {
		t.Fatalf("Ferron RenderManual: %v", err)
	}
	if !strings.Contains(fres.Content, "f.example.com.crt") || !strings.Contains(fres.Content, "www.f.example.com.crt") {
		t.Fatalf("H8: expected Ferron 7d window and redirect cert reuse:\n%s", fres.Content)
	}
	_ = x509.NewCertPool()
}

func TestV2914ReloadConfigSpawnsAndStopsPollers(t *testing.T) {
	root := t.TempDir()
	paths := NewPaths(root)
	_ = os.MkdirAll(filepath.Dir(paths.ConfigFile), 0o750)
	_ = os.MkdirAll(paths.StateDir, 0o750)

	cfg := &Config{
		EdgeID:      "edge-test-2",
		ProxyEngine: EngineAngie,
		Panels:      []PanelConfig{{PanelID: "p1", PanelName: "panel-1", URL: "http://127.0.0.1:1", Token: "t1", PollIntervalSec: 60}},
	}
	_ = SaveConfig(paths.ConfigFile, cfg)

	d, lock, err := NewDaemon(DaemonOptions{Paths: paths, Engine: NewAngieEngine(paths.EnginePathsFor(EngineAngie), nil)})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	defer func() { _ = lock.Release() }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Run(ctx)
	}()

	// Poll with a deadline for initial poller spawn (Run calls CheckAlive first).
	deadline := time.Now().Add(3 * time.Second)
	for {
		d.mu.Lock()
		n := len(d.pollerCancels)
		d.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("expected 1 active poller within deadline, got %d", n)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Add panel p2 via config reload -> poller spawned dynamically.
	cfg.Panels = append(cfg.Panels, PanelConfig{PanelID: "p2", PanelName: "panel-2", URL: "http://127.0.0.1:1", Token: "t2", PollIntervalSec: 60})
	_ = SaveConfig(paths.ConfigFile, cfg)
	if err := d.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig add p2: %v", err)
	}
	d.mu.Lock()
	if len(d.pollerCancels) != 2 {
		d.mu.Unlock()
		cancel()
		<-done
		t.Fatalf("expected 2 active pollers after add, got %d", len(d.pollerCancels))
	}
	d.mu.Unlock()

	// Remove panel p1 -> poller stopped cleanly.
	cfg.Panels = cfg.Panels[1:]
	_ = SaveConfig(paths.ConfigFile, cfg)
	if err := d.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig remove p1: %v", err)
	}
	d.mu.Lock()
	_, hasP1 := d.pollerCancels["p1"]
	_, hasP2 := d.pollerCancels["p2"]
	d.mu.Unlock()
	if hasP1 || !hasP2 {
		cancel()
		<-done
		t.Fatalf("expected p1 stopped and p2 running, hasP1=%v hasP2=%v", hasP1, hasP2)
	}

	// Re-add p1 -> poller restarts cleanly.
	cfg.Panels = append(cfg.Panels, PanelConfig{PanelID: "p1", PanelName: "panel-1", URL: "http://127.0.0.1:1", Token: "t1", PollIntervalSec: 60})
	_ = SaveConfig(paths.ConfigFile, cfg)
	if err := d.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig re-add p1: %v", err)
	}
	d.mu.Lock()
	count := len(d.pollerCancels)
	d.mu.Unlock()
	cancel()
	<-done
	if count != 2 {
		t.Fatalf("expected 2 pollers after re-add, got %d", count)
	}
}
