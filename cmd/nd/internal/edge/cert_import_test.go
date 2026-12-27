package edge

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func generateTestLeafCertAndKey(t *testing.T, hosts []string, notBefore, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	cn := "localhost"
	if len(hosts) > 0 {
		cn = hosts[0]
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     hosts,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestImportCaddyCertsAndManualExpiryFallback(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	caddyCertsDir := filepath.Join(root, "var", "lib", "caddy", ".local", "share", "caddy")
	caddyEtcDir := filepath.Join(root, "etc", "caddy")
	targetCertsDir := filepath.Join(root, "etc", "angie", "nd-edge", "certs")

	// 1. Valid cert in Caddy ACME dir (60 days remaining -> usable manual cert).
	certApp, keyApp := generateTestLeafCertAndKey(t, []string{"app.example.com"}, now.Add(-24*time.Hour), now.Add(60*24*time.Hour))
	appDir := filepath.Join(caddyCertsDir, "certificates", "acme-v02.api.letsencrypt.org-directory", "app.example.com")
	_ = os.MkdirAll(appDir, 0o755)
	_ = os.WriteFile(filepath.Join(appDir, "app.example.com.crt"), certApp, 0o644)
	_ = os.WriteFile(filepath.Join(appDir, "app.example.com.key"), keyApp, 0o600)

	// 2. Near-expiry cert in /etc/caddy (15 days remaining -> imported, but RenderPanel falls back to ACME!).
	certNear, keyNear := generateTestLeafCertAndKey(t, []string{"renew.example.com"}, now.Add(-60*24*time.Hour), now.Add(15*24*time.Hour))
	_ = os.MkdirAll(filepath.Join(caddyEtcDir, "custom-certs"), 0o755)
	_ = os.WriteFile(filepath.Join(caddyEtcDir, "custom-certs", "renew.example.com.crt"), certNear, 0o644)
	_ = os.WriteFile(filepath.Join(caddyEtcDir, "custom-certs", "renew.example.com.key"), keyNear, 0o600)

	// 3. Already-expired cert -> must NOT be imported.
	certExp, keyExp := generateTestLeafCertAndKey(t, []string{"expired.example.com"}, now.Add(-90*24*time.Hour), now.Add(-time.Hour))
	expDir := filepath.Join(caddyCertsDir, "certificates", "acme-v02.api.letsencrypt.org-directory", "expired.example.com")
	_ = os.MkdirAll(expDir, 0o755)
	_ = os.WriteFile(filepath.Join(expDir, "expired.example.com.crt"), certExp, 0o644)
	_ = os.WriteFile(filepath.Join(expDir, "expired.example.com.key"), keyExp, 0o600)

	imported, err := ImportCaddyCertsToDir(caddyCertsDir, caddyEtcDir, targetCertsDir, now)
	if err != nil {
		t.Fatalf("ImportCaddyCertsToDir: %v", err)
	}
	if len(imported) != 2 {
		t.Fatalf("expected 2 non-expired certs imported, got %d: %+v", len(imported), imported)
	}
	if _, err := os.Stat(filepath.Join(targetCertsDir, "expired.example.com.crt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired cert should not be imported, err=%v", err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(targetCertsDir, "app.example.com.key"))
		if err != nil {
			t.Fatalf("stat imported key: %v", err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("expected imported key perm 0600, got %o", st.Mode().Perm())
		}
	}

	// LoadUsableManualCert checks 30d renewal window.
	if _, _, _, ok := LoadUsableManualCert(targetCertsDir, "app.example.com", now, DefaultManualCertRenewWindow); !ok {
		t.Fatalf("expected app.example.com manual cert to be usable at 60d left")
	}
	if _, _, _, ok := LoadUsableManualCert(targetCertsDir, "renew.example.com", now, DefaultManualCertRenewWindow); ok {
		t.Fatalf("expected renew.example.com manual cert (15d left) to fall back to ACME")
	}

	// RenderPanel mixes manual cert for app.example.com and renewal handover for renew.example.com.
	// Even without a trusted root pool (e.g. leaf-only import, CF Origin CA, or stale CA bundle),
	// renew.example.com MUST keep serving its key-matched static cert while running `acme` in the
	// background so the site never drops to an empty $acme_cert_* store (C1/C2).
	eng := NewAngieEngine(NewAngieEnginePaths(root), nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)

	conf, err := eng.RenderPanel(RenderPanelInput{
		PanelID:    "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		PanelName:  "vps-1",
		ETag:       "etag-manual",
		OriginIPs:  []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		OriginPort: 443,
		CAStatus:   CAStatusMissing,
		Routes: []EdgeRoute{
			{
				ID:    "dom_1",
				Kind:  KindAppDomain,
				Hosts: []string{"app.example.com", "renew.example.com"},
			},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel: %v", err)
	}
	wantManual := "ssl_certificate " + filepath.ToSlash(filepath.Join(targetCertsDir, "app.example.com.crt")) + ";"
	if !strings.Contains(conf, wantManual) {
		t.Fatalf("expected manual ssl_certificate directive %q in:\n%s", wantManual, conf)
	}
	wantRenew := "ssl_certificate " + filepath.ToSlash(filepath.Join(targetCertsDir, "renew.example.com.crt")) + ";"
	if !strings.Contains(conf, "acme ") || !strings.Contains(conf, "server_name renew.example.com;") || !strings.Contains(conf, wantRenew) {
		t.Fatalf("expected near-expiry renew.example.com to keep static cert alongside acme in:\n%s", conf)
	}
	if strings.Contains(conf, "$acme_cert_") {
		t.Fatalf("must NOT render $acme_cert_* when ACME store is empty:\n%s", conf)
	}

	// Build a trusted root pool matching the test certs so we can verify the
	// 3-state zero-downtime handover (static -> static+acme -> $acme_cert_*).
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certApp)
	roots.AppendCertsFromPEM(certNear)
	eng.SetManualCertRoots(roots)

	// Advance clock past 30d window for app.example.com with NO ACME cert yet:
	// Angie MUST keep serving app.example.com.crt while running `acme <clientID>;`
	// in the background (zero downtime!).
	acmeDir := filepath.Join(root, "var", "lib", "angie", "acme")
	baseID := angieRouteIdent("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "dom_1")
	_ = os.MkdirAll(filepath.Join(acmeDir, strings.ToLower(baseID)), 0o700)
	// Simulate Angie's 0-byte placeholder certificate.pem on failed issuance.
	_ = os.WriteFile(filepath.Join(acmeDir, strings.ToLower(baseID), "certificate.pem"), nil, 0o640)

	eng.SetManualCertClock(func() time.Time { return now.Add(35 * 24 * time.Hour) }, DefaultManualCertRenewWindow)
	confPending, err := eng.RenderPanel(RenderPanelInput{
		PanelID:    "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		PanelName:  "vps-1",
		ETag:       "etag-manual",
		OriginIPs:  []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		OriginPort: 443,
		CAStatus:   CAStatusMissing,
		Routes: []EdgeRoute{
			{
				ID:    "dom_1",
				Kind:  KindAppDomain,
				Hosts: []string{"app.example.com"},
			},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel pending ACME: %v", err)
	}
	if !strings.Contains(confPending, "app.example.com.crt") {
		t.Fatalf("expected valid static cert retained while ACME cert is 0 bytes, got:\n%s", confPending)
	}
	if !strings.Contains(confPending, "acme "+baseID+";") || !strings.Contains(confPending, "acme_client "+baseID+" ") {
		t.Fatalf("expected background acme directive alongside static cert, got:\n%s", confPending)
	}
	if strings.Contains(confPending, "$acme_cert_") {
		t.Fatalf("must NOT switch to $acme_cert_* before certificate.pem is valid, got:\n%s", confPending)
	}

	// Once Angie finishes issuing a valid ACME cert covering app.example.com,
	// RenderPanel switches cleanly to $acme_cert_<baseID>.
	acmeCert, acmeKey := generateTestLeafCertAndKey(t, []string{"app.example.com"}, now.Add(34*24*time.Hour), now.Add(124*24*time.Hour))
	roots.AppendCertsFromPEM(acmeCert)
	_ = os.WriteFile(filepath.Join(acmeDir, strings.ToLower(baseID), "certificate.pem"), acmeCert, 0o640)
	_ = os.WriteFile(filepath.Join(acmeDir, strings.ToLower(baseID), "private.key"), acmeKey, 0o600)

	confReady, err := eng.RenderPanel(RenderPanelInput{
		PanelID:    "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		PanelName:  "vps-1",
		ETag:       "etag-manual",
		OriginIPs:  []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		OriginPort: 443,
		CAStatus:   CAStatusMissing,
		Routes: []EdgeRoute{
			{
				ID:    "dom_1",
				Kind:  KindAppDomain,
				Hosts: []string{"app.example.com"},
			},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel ACME ready: %v", err)
	}
	if strings.Contains(confReady, "app.example.com.crt") || !strings.Contains(confReady, "$acme_cert_"+baseID) {
		t.Fatalf("expected switch to $acme_cert_%s once ACME cert is valid, got:\n%s", baseID, confReady)
	}
}

func TestAngieSeparateSANHandoverAndErrorClassifier(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)

	apexCert, apexKey := generateTestLeafCertAndKey(t, []string{"emwbd.site"}, now.Add(-60*24*time.Hour), now.Add(20*24*time.Hour))
	wwwCert, wwwKey := generateTestLeafCertAndKey(t, []string{"www.emwbd.site"}, now.Add(-60*24*time.Hour), now.Add(20*24*time.Hour))
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "emwbd.site.crt"), apexCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "emwbd.site.key"), apexKey, 0o600)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "www.emwbd.site.crt"), wwwCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "www.emwbd.site.key"), wwwKey, 0o600)

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(apexCert)
	roots.AppendCertsFromPEM(wwwCert)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)
	eng.SetManualCertRoots(roots)

	panelID := "1b8e1a3e-71ad-4ae4-b204-c839db7f70c2"
	baseID := angieRouteIdent(panelID, "dom_19")

	// Single-host ACME cert (missing www.emwbd.site) must NOT trigger cutover!
	acmeDir := filepath.Join(ep.CertsDir, strings.ToLower(baseID))
	_ = os.MkdirAll(acmeDir, 0o700)
	singleACMECert, singleACMEKey := generateTestLeafCertAndKey(t, []string{"emwbd.site"}, now.Add(-time.Hour), now.Add(89*24*time.Hour))
	roots.AppendCertsFromPEM(singleACMECert)
	_ = os.WriteFile(filepath.Join(acmeDir, "certificate.pem"), singleACMECert, 0o640)
	_ = os.WriteFile(filepath.Join(acmeDir, "private.key"), singleACMEKey, 0o600)

	conf, err := eng.RenderPanel(RenderPanelInput{
		PanelID:   panelID,
		PanelName: "panel.gcloud.lol",
		ETag:      "etag-1",
		OriginIPs: []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		CAStatus:  CAStatusOK,
		Routes: []EdgeRoute{
			{ID: "dom_19", Kind: KindAppDomain, Hosts: []string{"emwbd.site", "www.emwbd.site"}},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel: %v", err)
	}
	if got := strings.Count(conf, "acme_client "+baseID+" "); got != 1 {
		t.Fatalf("expected exactly 1 acme_client declaration, got %d:\n%s", got, conf)
	}
	if got := strings.Count(conf, "\tacme "+baseID+";"); got != 2 {
		t.Fatalf("expected both separate static blocks to reference acme %s, got %d:\n%s", baseID, got, conf)
	}
	if !strings.Contains(conf, "emwbd.site.crt") || !strings.Contains(conf, "www.emwbd.site.crt") {
		t.Fatalf("expected both separate static certs retained until ACME covers both SANs:\n%s", conf)
	}
	if strings.Contains(conf, "$acme_cert_") {
		t.Fatalf("must NOT switch to $acme_cert_* while www.emwbd.site is missing from ACME cert:\n%s", conf)
	}

	// Verify in-place cert replacement changes ComputeCertFilesHash.
	certPath := filepath.Join(ep.ManualCertsDir, "emwbd.site.crt")
	h1 := ComputeCertFilesHash([]string{certPath})
	newCert, _ := generateTestLeafCertAndKey(t, []string{"emwbd.site"}, now.Add(-time.Hour), now.Add(60*24*time.Hour))
	_ = os.WriteFile(certPath, newCert, 0o644)
	h2 := ComputeCertFilesHash([]string{certPath})
	if h1 == "" || h2 == "" || h1 == h2 {
		t.Fatalf("expected cert hash change on in-place replacement: h1=%q h2=%q", h1, h2)
	}

	// Verify ClassifyAngieErrorLog parses real Angie ACME failure lines.
	sampleLog := `2026/12/26 18:44:19 [error] 97#97: ACME: ACME challenge failed, server returned: During secondary validation: 2606:4700:3031::ac43:9491: Invalid response from https://emwbd.site/.well-known/acme-challenge/A2swYd6U: 403, acme_client: "nd_74a91a_dom_19_e781d4"
2026/12/26 18:45:00 [error] 95#95: ACME: ACME challenge failed, server returned: 2a02:4780:4c:d4::1: Invalid response from http://desimm.cloud/.well-known/acme-challenge/xyz: 404, acme_client: "nd_u_desimm"
2026/12/17 04:17:36 [error] 35#35: ACME: ACME challenge failed, server returned: 2606:4700:3030::1: Invalid response from http://uncutbabe.com/.well-known/acme-challenge/abc: 521, acme_client: "nd_u_uncutbabe"`

	if got := ClassifyAngieErrorLog([]byte(sampleLog), "emwbd.site"); !strings.Contains(got, "403") {
		t.Fatalf("expected 403 classification for emwbd.site, got %q", got)
	}
	if got := ClassifyAngieErrorLog([]byte(sampleLog), "desimm.cloud"); !strings.Contains(got, "404") {
		t.Fatalf("expected 404 classification for desimm.cloud, got %q", got)
	}
	if got := ClassifyAngieErrorLog([]byte(sampleLog), "uncutbabe.com"); !strings.Contains(got, "521") {
		t.Fatalf("expected 521 classification for uncutbabe.com, got %q", got)
	}
	if got := ClassifyAngieErrorLog([]byte(sampleLog), "unrelated.example.com"); got != "" {
		t.Fatalf("expected empty classification for unrelated host, got %q", got)
	}
}

func TestAngieApplierReconcilerAndDaemonLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	paths := NewPaths(root)

	var validatedFiles []string
	var reloadAttempt int
	var failFirstReload bool
	runner := &AngieRunner{
		MainConfig:  paths.EnginePathsFor(EngineAngie).MainConfig,
		ServiceUnit: DefaultAngieServiceUnit,
		lookPath:    func(string) (string, error) { return "", errors.New("no systemctl") },
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "angie" && len(args) >= 3 && args[0] == "-t" {
				validatedFiles = append(validatedFiles, args[2])
				raw, _ := os.ReadFile(args[2])
				if strings.Contains(string(raw), ".angie.conf.validate.") {
					// Check panels inside validation dir for panel-bad.conf.
					for _, line := range strings.Split(string(raw), "\n") {
						if strings.Contains(line, ".panels.validate.") {
							glob := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "include "), ";"))
							dir := filepath.Dir(filepath.FromSlash(glob))
							if _, err := os.Stat(filepath.Join(dir, "panel-bad.conf")); err == nil {
								return []byte("invalid panel-bad"), errors.New("exit 1")
							}
						}
					}
				}
				return []byte("angie: configuration file test is successful\n"), nil
			}
			if name == "angie" && len(args) >= 2 && args[0] == "-s" && args[1] == "reload" {
				reloadAttempt++
				if failFirstReload && reloadAttempt == 1 {
					return []byte("bind failed"), errors.New("exit 1")
				}
				return nil, nil
			}
			if name == "angie" && len(args) == 1 && args[0] == "-v" {
				return []byte("Angie version: Angie/1.12.4\n"), nil
			}
			return nil, nil
		},
	}

	eng := NewAngieEngine(paths.EnginePathsFor(EngineAngie), runner)
	applier := NewApplierForEngine(paths, eng)
	dnsGate := NewDNSGate(DNSGateOptions{Off: true})
	cfIPs := NewCFIPStore()
	systemd := &fakeSystemdRunner{active: true}
	rec := NewReconcilerWithEngine(paths, eng, dnsGate, applier, nil, systemd, cfIPs)

	cfg := &Config{
		EdgeID:      "edge-angie",
		ProxyEngine: EngineAngie,
		ACMEEmail:   "ops@example.com",
		DNSGateOff:  true,
		Panels: []PanelConfig{
			{PanelID: "panel-good", PanelName: "good", RegisteredAt: now},
		},
	}
	stGood := NewPanelState("panel-good", "good")
	stGood.LastGoodETag = "etag-1"
	stGood.LastGood = &RoutesResponse{
		APIVersion: 1,
		PanelID:    "panel-good",
		ETag:       "etag-1",
		Origin:     OriginInfo{IPs: []string{"204.136.10.51"}, Port: 443, CAStatus: CAStatusMissing},
		Routes:     []EdgeRoute{{ID: "dom_1", Hosts: []string{"good.example.com"}, TrustedProxy: true}},
	}
	states := map[string]*PanelState{"panel-good": stGood}
	claims := NewClaimsStore()
	meta := &ApplyMeta{}

	// 1. Apply gen 1 for Angie via Reconciler.
	out, err := rec.ReconcileOnce(ctx, cfg, states, claims, meta, false, false, now)
	if err != nil || !out.Applied || out.Generation != 1 {
		t.Fatalf("angie reconcile 1 failed: out=%+v err=%v", out, err)
	}
	if len(validatedFiles) == 0 {
		t.Fatalf("expected angie -t validation to run")
	}
	ep := eng.Paths()
	if _, err := os.Stat(ep.GlobalFile); err != nil {
		t.Fatalf("expected %s written: %v", ep.GlobalFile, err)
	}
	if _, err := os.Stat(ep.CommonFile); err != nil {
		t.Fatalf("expected %s written: %v", ep.CommonFile, err)
	}
	panelsDir, err := ReadDirLink(ep.PanelsLink)
	if err != nil {
		t.Fatalf("ReadDirLink(%s): %v", ep.PanelsLink, err)
	}
	if _, err := os.Stat(filepath.Join(panelsDir, "panel-good.conf")); err != nil {
		t.Fatalf("expected panel-good.conf in %s: %v", panelsDir, err)
	}

	// 2. RebuildClaimsFromDir supports .conf files.
	rebuilt, err := RebuildClaimsFromDir(panelsDir, ".conf", now)
	if err != nil {
		t.Fatalf("RebuildClaimsFromDir: %v", err)
	}
	if cl, ok := rebuilt.Claims["good.example.com"]; !ok || cl.PanelID != "panel-good" {
		t.Fatalf("expected rebuilt claim for good.example.com -> panel-good, got %+v", rebuilt.Claims)
	}

	// 3. Unchanged re-apply is NoOp.
	out2, err := rec.ReconcileOnce(ctx, cfg, states, claims, meta, false, false, now.Add(time.Minute))
	if err != nil || !out2.NoOp {
		t.Fatalf("expected NoOp on unchanged Angie reconcile, got out=%+v err=%v", out2, err)
	}

	// 4. Reload failure rolls back to previous generation.
	failFirstReload = true
	reloadAttempt = 0
	stGood.LastGoodETag = "etag-2"
	stGood.LastGood.ETag = "etag-2"
	stGood.LastGood.Routes[0].Hosts = []string{"good2.example.com"}
	_, err = rec.ReconcileOnce(ctx, cfg, states, claims, meta, false, false, now.Add(2*time.Minute))
	if err == nil {
		t.Fatalf("expected reload failure")
	}
	afterRB, _ := ReadDirLink(ep.PanelsLink)
	if afterRB != panelsDir {
		t.Fatalf("expected rollback to %s, got %s", panelsDir, afterRB)
	}
	failFirstReload = false
}

func TestDaemonReportsAngieVersionInStatusRequest(t *testing.T) {
	root := t.TempDir()
	paths := NewPaths(root)

	var mu sync.Mutex
	var statuses []StatusRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/edge/routes":
			_ = json.NewEncoder(w).Encode(RoutesResponse{
				APIVersion: 1,
				PanelID:    "panel-ang",
				ETag:       "etag-a",
				Origin:     OriginInfo{IPs: []string{"204.136.10.51"}, Port: 443, CAStatus: CAStatusMissing},
				Routes:     []EdgeRoute{{ID: "r1", Hosts: []string{"ang.example.com"}}},
				Node:       NodeInfo{ID: 1, IP: "107.189.6.222"},
			})
		case "/api/v1/edge/status":
			var st StatusRequest
			if err := json.NewDecoder(r.Body).Decode(&st); err == nil {
				mu.Lock()
				statuses = append(statuses, st)
				mu.Unlock()
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := &Config{
		EdgeID:      "edge-ang-daemon",
		ProxyEngine: EngineAngie,
		ShieldIPs:   []string{"107.189.6.222"},
		DNSGateOff:  true,
		Panels: []PanelConfig{{
			PanelID:         "panel-ang",
			PanelName:       "ang",
			ShieldNodeID:    1,
			URL:             srv.URL,
			Token:           "tok",
			PollIntervalSec: 1,
			RegisteredAt:    time.Now().UTC(),
			InsecureHTTP:    true,
		}},
	}
	if err := SaveConfig(paths.ConfigFile, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	runner := &AngieRunner{
		MainConfig:  paths.EnginePathsFor(EngineAngie).MainConfig,
		ServiceUnit: DefaultAngieServiceUnit,
		lookPath:    func(string) (string, error) { return "/usr/bin/systemctl", nil },
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "systemctl" && len(args) >= 2 && args[0] == "is-active" && args[1] == "angie.service" {
				return []byte("active\n"), nil
			}
			if name == "angie" && len(args) >= 1 && args[0] == "-v" {
				return []byte("Angie version: Angie/1.12.4\n"), nil
			}
			return []byte("ok\n"), nil
		},
	}
	eng := NewAngieEngineWithConfig(paths.EnginePathsFor(EngineAngie), cfg, runner)
	systemd := &fakeSystemdRunner{active: true}
	d, lock, err := NewDaemon(DaemonOptions{
		Paths:            paths,
		EdgeVersion:      "0.1.0",
		Engine:           eng,
		Systemd:          systemd,
		DNSResolver:      newFakeDNSResolver(),
		DebounceDelay:    15 * time.Millisecond,
		MinApplyInterval: 15 * time.Millisecond,
		StatusInterval:   40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	defer lock.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	deadline := time.Now().Add(1200 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(statuses)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(statuses) == 0 {
		t.Fatalf("expected at least one status post")
	}
	last := statuses[len(statuses)-1]
	if last.CaddyVersion != "1.12.4" || !last.CaddyRunning {
		t.Fatalf("expected active angie version 1.12.4 and running=true in StatusRequest, got version=%q running=%v", last.CaddyVersion, last.CaddyRunning)
	}
}
