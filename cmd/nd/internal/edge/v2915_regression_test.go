package edge

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func generateTrustedTestCAAndLeaf(t *testing.T, dnsNames []string, notBefore, notAfter time.Time) (pool *x509.CertPool, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Root CA"},
		NotBefore:             notBefore.Add(-time.Hour),
		NotAfter:              notAfter.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(caCert)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return pool, certPEM, keyPEM
}

func TestV2915HAUnnamedErrorDoesNotIsolateHealthyPanel(t *testing.T) {
	root := t.TempDir()
	paths := NewPaths(root)
	ep := paths.EnginePathsFor(EngineAngie)

	failNext := true
	fake := &AngieRunner{
		MainConfig:  ep.MainConfig,
		ServiceUnit: DefaultAngieServiceUnit,
		lookPath:    func(string) (string, error) { return "", errors.New("no systemctl") },
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "angie" && len(args) >= 1 && args[0] == "-t" && failNext {
				return []byte("signal: killed"), errors.New("signal: killed")
			}
			return []byte("syntax is ok"), nil
		},
	}
	eng := NewAngieEngine(ep, fake)
	ap := NewApplierForEngine(paths, eng)
	meta := &ApplyMeta{}
	now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)

	in := ApplyInput{
		GlobalFiles: map[string]string{ep.MainConfig: eng.RenderMainConfig(ep.GlobalFile, ep.CommonFile, ep.UserDir, ep.PanelsLink), ep.GlobalFile: "events {}\n"},
		CommonFiles: map[string]string{ep.CommonFile: "resolver 1.1.1.1;\n"},
		Panels: []PanelRenderArtifact{
			{PanelID: "panel-a", CaddyBytes: []byte("server { server_name a.example; }\n")},
			{PanelID: "panel-b", CaddyBytes: []byte("server { server_name b.example; }\n"), Changed: true},
		},
	}

	if _, err := ap.Apply(context.Background(), in, meta, now); err == nil {
		t.Fatal("expected unnamed transient error to fail apply")
	}
	if len(meta.IsolatedPanelHashes) != 0 || len(meta.IsolatedPanelReasons) != 0 {
		t.Fatalf("H-A: unnamed error must never persist panel isolation: hashes=%v reasons=%v", meta.IsolatedPanelHashes, meta.IsolatedPanelReasons)
	}

	failNext = false
	res, err := ap.Apply(context.Background(), in, meta, now.Add(2*time.Minute))
	if err != nil || !res.Applied {
		t.Fatalf("expected clean recovery after transient error, res=%+v err=%v", res, err)
	}
}

func TestV2915HAAndHBCertFixRecoversAndNoOpKeepsIsolationReason(t *testing.T) {
	root := t.TempDir()
	paths := NewPaths(root)
	ep := paths.EnginePathsFor(EngineAngie)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)
	certPath := filepath.Join(ep.ManualCertsDir, "b.example.crt")
	_ = os.WriteFile(certPath, []byte("BAD"), 0o644)

	fake := &AngieRunner{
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
							data, _ := os.ReadFile(certPath)
							if strings.TrimSpace(string(data)) == "BAD" {
								// M2: error names only the cert path, NOT panel-b.conf!
								return []byte(`cannot load certificate "` + filepath.ToSlash(certPath) + `"`), errors.New("exit 1")
							}
						}
					}
				}
			}
			return []byte("syntax is ok"), nil
		},
	}
	eng := NewAngieEngine(ep, fake)
	ap := NewApplierForEngine(paths, eng)
	meta := &ApplyMeta{}
	now := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)

	in := ApplyInput{
		GlobalFiles: map[string]string{ep.MainConfig: eng.RenderMainConfig(ep.GlobalFile, ep.CommonFile, ep.UserDir, ep.PanelsLink), ep.GlobalFile: "events {}\n"},
		CommonFiles: map[string]string{ep.CommonFile: "resolver 1.1.1.1;\n"},
		Panels: []PanelRenderArtifact{
			{PanelID: "panel-a", CaddyBytes: []byte("server {\n\tserver_name a.example;\n}\n")},
			{PanelID: "panel-b", CaddyBytes: []byte("server {\n\tserver_name b.example;\n\tssl_certificate " + filepath.ToSlash(certPath) + ";\n}\n")},
		},
	}

	res, err := ap.Apply(context.Background(), in, meta, now)
	if err != nil || !res.Applied {
		t.Fatalf("expected apply isolating panel-b only, res=%+v err=%v", res, err)
	}
	if _, ok := res.IsolatedPanels["panel-b"]; !ok {
		t.Fatalf("M2: expected panel-b isolated via cert path ownership, got %v", res.IsolatedPanels)
	}
	if _, ok := res.IsolatedPanels["panel-a"]; ok {
		t.Fatalf("M2: panel-a must stay live, got %v", res.IsolatedPanels)
	}

	// H-B: subsequent NoOp tick must STILL report panel-b in IsolatedPanels.
	resNoOp, err := ap.Apply(context.Background(), in, meta, now.Add(5*time.Minute))
	if err != nil || !resNoOp.NoOp {
		t.Fatalf("expected NoOp tick while cert still broken, res=%+v err=%v", resNoOp, err)
	}
	if _, ok := resNoOp.IsolatedPanels["panel-b"]; !ok {
		t.Fatalf("H-B: expected isolated reason preserved on NoOp tick, got %v", resNoOp.IsolatedPanels)
	}

	// H-A: replacing the broken cert in place immediately changes panelIsolationHash
	// and re-admits panel-b even with >=2 panels.
	_ = os.WriteFile(certPath, []byte("GOOD"), 0o644)
	resFix, err := ap.Apply(context.Background(), in, meta, now.Add(6*time.Minute))
	if err != nil || !resFix.Applied {
		t.Fatalf("H-A: expected panel-b re-admitted after in-place cert fix, res=%+v err=%v", resFix, err)
	}
	if len(meta.IsolatedPanelHashes) != 0 || len(meta.IsolatedPanelReasons) != 0 {
		t.Fatalf("expected isolation metadata cleared, hashes=%v reasons=%v", meta.IsolatedPanelHashes, meta.IsolatedPanelReasons)
	}
}

func TestV2915HARecheckIsolatedRecoversViaValidateOnly(t *testing.T) {
	root := t.TempDir()
	paths := NewPaths(root)
	ep := paths.EnginePathsFor(EngineAngie)

	broken := true
	reloads := 0
	fake := &AngieRunner{
		MainConfig:  ep.MainConfig,
		ServiceUnit: DefaultAngieServiceUnit,
		lookPath:    func(string) (string, error) { return "", errors.New("no systemctl") },
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "angie" && len(args) >= 3 && args[0] == "-t" && broken {
				raw, _ := os.ReadFile(args[2])
				for _, line := range strings.Split(string(raw), "\n") {
					if strings.Contains(line, ".panels.validate.") {
						glob := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "include "), ";"))
						dir := filepath.Dir(filepath.FromSlash(glob))
						if _, err := os.Stat(filepath.Join(dir, "panel-b.conf")); err == nil {
							return []byte("emerg: error in panel-b.conf:5"), errors.New("exit 1")
						}
					}
				}
			}
			if name == "angie" && len(args) >= 2 && args[0] == "-s" && args[1] == "reload" {
				reloads++
				return nil, nil
			}
			return []byte("syntax is ok"), nil
		},
	}
	eng := NewAngieEngine(ep, fake)
	ap := NewApplierForEngine(paths, eng)
	meta := &ApplyMeta{}
	now := time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)

	in := ApplyInput{
		GlobalFiles: map[string]string{ep.MainConfig: eng.RenderMainConfig(ep.GlobalFile, ep.CommonFile, ep.UserDir, ep.PanelsLink), ep.GlobalFile: "events {}\n"},
		CommonFiles: map[string]string{ep.CommonFile: "resolver 1.1.1.1;\n"},
		Panels: []PanelRenderArtifact{
			{PanelID: "panel-a", CaddyBytes: []byte("server { server_name a.example; }\n")},
			{PanelID: "panel-b", CaddyBytes: []byte("server { server_name b.example; }\n")},
		},
	}
	res, err := ap.Apply(context.Background(), in, meta, now)
	if err != nil || !res.Applied || reloads != 1 {
		t.Fatalf("initial apply failed: res=%+v reloads=%d err=%v", res, reloads, err)
	}
	// External fix occurs; after 15m recheck window validate-only passes and triggers reload.
	broken = false
	res2, err := ap.Apply(context.Background(), in, meta, now.Add(16*time.Minute))
	if err != nil || !res2.Applied || reloads != 2 {
		t.Fatalf("H-A: expected validate-only recheck to restore panel-b, res=%+v reloads=%d err=%v", res2, reloads, err)
	}
	if len(meta.IsolatedPanelHashes) != 0 {
		t.Fatalf("expected isolated hashes cleared, got %v", meta.IsolatedPanelHashes)
	}
}

func TestV2915HCAddingHostKeepsValidSharedACMECertOverExpiredManual(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)

	panelID := "1b8e1a3e-71ad-4ae4-b204-c839db7f70c2"
	baseID := angieRouteIdent(panelID, "dom_10")

	// Expired static cert for a.example.com on disk.
	roots, expCert, expKey := generateTrustedTestCAAndLeaf(t, []string{"a.example.com"}, now.Add(-120*24*time.Hour), now.Add(-2*24*time.Hour))
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "a.example.com.crt"), expCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "a.example.com.key"), expKey, 0o600)

	// Valid shared ACME cert covering a.example.com + b.example.com (NOT c.example.com).
	acmeStore := filepath.Join(ep.CertsDir, strings.ToLower(baseID))
	_ = os.MkdirAll(acmeStore, 0o750)
	_, acmeCert, acmeKey := generateTrustedTestCAAndLeaf(t, []string{"a.example.com", "b.example.com"}, now.Add(-10*24*time.Hour), now.Add(80*24*time.Hour))
	_ = os.WriteFile(filepath.Join(acmeStore, "certificate.pem"), acmeCert, 0o644)
	_ = os.WriteFile(filepath.Join(acmeStore, "private.key"), acmeKey, 0o600)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)
	// Leave manualCertRoots nil (production behavior).
	_ = roots

	conf, err := eng.RenderPanel(RenderPanelInput{
		PanelID:   panelID,
		PanelName: "panel.gcloud.lol",
		ETag:      "etag-hc",
		OriginIPs: []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		CAStatus:  CAStatusOK,
		Routes: []EdgeRoute{
			{ID: "dom_10", Hosts: []string{"a.example.com", "b.example.com", "c.example.com"}},
		},
	})
	if err != nil {
		t.Fatalf("RenderPanel: %v", err)
	}
	if strings.Contains(conf, "a.example.com.crt") {
		t.Fatalf("H-C: must NOT regress a.example.com to expired static cert when valid ACME cert covers it:\n%s", conf)
	}
	if !strings.Contains(conf, "ssl_certificate $acme_cert_"+baseID+";") {
		t.Fatalf("H-C: expected valid ACME cert reused:\n%s", conf)
	}
	if got := strings.Count(conf, "acme_client "+baseID+" "); got != 1 {
		t.Fatalf("expected exactly 1 acme_client, got %d:\n%s", got, conf)
	}
}

func TestV2915H2LongerLivedTrustedManualBeatsExpiringACME(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)

	panelID := "1b8e1a3e-71ad-4ae4-b204-c839db7f70c2"
	baseID := angieRouteIdent(panelID, "dom_20")

	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Shared Test CA"},
		NotBefore:             now.Add(-365 * 24 * time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	roots := x509.NewCertPool()
	roots.AddCert(caCert)

	signLeaf := func(host string, nb, na time.Time, serial int64) ([]byte, []byte) {
		lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		lt := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: host},
			DNSNames:     []string{host},
			NotBefore:    nb,
			NotAfter:     na,
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, _ := x509.CreateCertificate(rand.Reader, lt, caCert, &lk.PublicKey, caKey)
		kd, _ := x509.MarshalECPrivateKey(lk)
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
	}

	// Trusted manual cert: 25d remaining (within 30d renew window).
	manCert, manKey := signLeaf("h2.example.com", now.Add(-65*24*time.Hour), now.Add(25*24*time.Hour), 10)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "h2.example.com.crt"), manCert, 0o644)
	_ = os.WriteFile(filepath.Join(ep.ManualCertsDir, "h2.example.com.key"), manKey, 0o600)

	// ACME cert: only 1d remaining -> must NOT replace 25d trusted manual cert!
	acmeStore := filepath.Join(ep.CertsDir, strings.ToLower(baseID))
	_ = os.MkdirAll(acmeStore, 0o750)
	acmeCert, acmeKey := signLeaf("h2.example.com", now.Add(-89*24*time.Hour), now.Add(24*time.Hour), 11)
	_ = os.WriteFile(filepath.Join(acmeStore, "certificate.pem"), acmeCert, 0o644)
	_ = os.WriteFile(filepath.Join(acmeStore, "private.key"), acmeKey, 0o600)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)
	eng.SetManualCertRoots(roots)

	conf, err := eng.RenderPanel(RenderPanelInput{
		PanelID:   panelID,
		PanelName: "panel.gcloud.lol",
		OriginIPs: []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		CAStatus:  CAStatusOK,
		Routes:    []EdgeRoute{{ID: "dom_20", Hosts: []string{"h2.example.com"}}},
	})
	if err != nil {
		t.Fatalf("RenderPanel: %v", err)
	}
	if !strings.Contains(conf, "h2.example.com.crt") || !strings.Contains(conf, "acme "+baseID+";") {
		t.Fatalf("H2: expected 25d trusted manual cert retained with background acme:\n%s", conf)
	}

	// Now write an 89d ACME cert -> must switch to $acme_cert_*.
	acmeLong, acmeLongKey := signLeaf("h2.example.com", now.Add(-time.Hour), now.Add(89*24*time.Hour), 12)
	_ = os.WriteFile(filepath.Join(acmeStore, "certificate.pem"), acmeLong, 0o644)
	_ = os.WriteFile(filepath.Join(acmeStore, "private.key"), acmeLongKey, 0o600)

	conf2, err := eng.RenderPanel(RenderPanelInput{
		PanelID:   panelID,
		PanelName: "panel.gcloud.lol",
		OriginIPs: []netip.Addr{netip.MustParseAddr("204.136.10.51")},
		CAStatus:  CAStatusOK,
		Routes:    []EdgeRoute{{ID: "dom_20", Hosts: []string{"h2.example.com"}}},
	})
	if err != nil {
		t.Fatalf("RenderPanel 2: %v", err)
	}
	if !strings.Contains(conf2, "ssl_certificate $acme_cert_"+baseID+";") {
		t.Fatalf("H2: expected 89d ACME cert to take over from 25d manual cert:\n%s", conf2)
	}
}

func TestV2915M1EmptyManualCertsHashTriggersReloadOnce(t *testing.T) {
	root := t.TempDir()
	paths := NewPaths(root)
	ep := paths.EnginePathsFor(EngineAngie)
	_ = os.MkdirAll(ep.ManualCertsDir, 0o750)
	certPath := filepath.Join(ep.ManualCertsDir, "a.example.crt")
	_ = os.WriteFile(certPath, []byte("CERT-V2"), 0o644)

	eng := NewAngieEngine(ep, &AngieRunner{
		MainConfig:  ep.MainConfig,
		ServiceUnit: DefaultAngieServiceUnit,
		lookPath:    func(string) (string, error) { return "", errors.New("no systemctl") },
		runCmd:      func(context.Context, string, ...string) ([]byte, error) { return []byte("syntax is ok"), nil },
	})
	ap := NewApplierForEngine(paths, eng)
	now := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)

	in := ApplyInput{
		GlobalFiles: map[string]string{ep.MainConfig: eng.RenderMainConfig(ep.GlobalFile, ep.CommonFile, ep.UserDir, ep.PanelsLink), ep.GlobalFile: "events {}\n"},
		CommonFiles: map[string]string{ep.CommonFile: "resolver 1.1.1.1;\n"},
		Panels: []PanelRenderArtifact{
			{PanelID: "panel-a", CaddyBytes: []byte("server {\n\tssl_certificate " + filepath.ToSlash(certPath) + ";\n}\n")},
		},
	}

	// First apply records ManualCertsHash.
	meta := &ApplyMeta{}
	if _, err := ap.Apply(context.Background(), in, meta, now); err != nil {
		t.Fatal(err)
	}
	// Simulate upgrade from pre-v2.9.13 where ManualCertsHash is empty.
	meta.ManualCertsHash = ""
	res, err := ap.Apply(context.Background(), in, meta, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Applied || res.NoOp {
		t.Fatalf("M1: expected reload once when ManualCertsHash is empty, got res=%+v", res)
	}
	if meta.ManualCertsHash == "" {
		t.Fatal("M1: expected ManualCertsHash populated after reload")
	}
}

func TestV2915M3LegacyStorePreservedWhenEnablingWWW(t *testing.T) {
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	root := t.TempDir()
	ep := NewAngieEnginePaths(root)
	entry := ManualDomainEntry{
		ID:        "m_abc123def456",
		Domain:    "legacy.example.com",
		WWW:       true,
		TLS:       ManualTLSAuto,
		Enabled:   true,
		Upstreams: []ManualUpstream{{Scheme: "http", Host: "127.0.0.1", Port: 8080}},
	}
	zoneBase := "nd_abc123def456"
	legacyStore := filepath.Join(ep.CertsDir, zoneBase+"_0")
	_ = os.MkdirAll(legacyStore, 0o750)
	_, acmeCert, acmeKey := generateTrustedTestCAAndLeaf(t, []string{"legacy.example.com"}, now.Add(-5*24*time.Hour), now.Add(85*24*time.Hour))
	_ = os.WriteFile(filepath.Join(legacyStore, "certificate.pem"), acmeCert, 0o644)
	_ = os.WriteFile(filepath.Join(legacyStore, "private.key"), acmeKey, 0o600)

	eng := NewAngieEngine(ep, nil)
	eng.SetManualCertClock(func() time.Time { return now }, DefaultManualCertRenewWindow)
	res, err := eng.RenderManual([]ManualDomainEntry{entry}, ManualRenderOptions{Now: now, CertsDir: ep.CertsDir, ManualCertsDir: ep.ManualCertsDir})
	if err != nil {
		t.Fatalf("RenderManual: %v", err)
	}
	if !strings.Contains(res.Content, "ssl_certificate $acme_cert_"+zoneBase+"_0;") {
		t.Fatalf("M3: expected legacy _0 ACME store preserved when www toggled on:\n%s", res.Content)
	}
}

func TestV2915ClassifierAndAnchorAndSANRankingAndKeyFirstPEM(t *testing.T) {
	// Anchored offender match prevents a.conf matching inside ba.conf or web-panel.conf.
	panels := []PanelRenderArtifact{
		{PanelID: "a", CaddyBytes: []byte("server {}\n")},
		{PanelID: "ba", CaddyBytes: []byte("server {}\n")},
	}
	idx, named := findOffenderIndexFromError(panels, "emerg: open() /etc/angie/panels/ba.conf:12 failed", ".conf")
	if !named || idx != 1 {
		t.Fatalf("expected ba (idx 1), got idx=%d named=%v", idx, named)
	}

	// Classifier: : 404 before unauthorized, no false caa/dns match on base64url token.
	got404 := ClassifyAngieErrorLog([]byte(`2026/12/27 ACME: challenge failed https://emwbd.site/.well-known/acme-challenge/abcaadns123: 404, unauthorized`), "emwbd.site")
	if !strings.HasPrefix(got404, "challenge 404") {
		t.Fatalf("expected 404 classification, got %q", got404)
	}
	gotUnknown := ClassifyAngieErrorLog([]byte(`2026/12/27 ACME: challenge failed https://emwbd.site/.well-known/acme-challenge/xyzcaadnsxyz: 500, server error`), "emwbd.site")
	if strings.HasPrefix(gotUnknown, "caa:") || strings.HasPrefix(gotUnknown, "dns/") {
		t.Fatalf("base64url token caused false caa/dns classification: %q", gotUnknown)
	}

	// SAN ranking: 60d SAN cert beats 1d <host>.crt.
	now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	_, shortCert, shortKey := generateTrustedTestCAAndLeaf(t, []string{"san.example.com"}, now.Add(-89*24*time.Hour), now.Add(24*time.Hour))
	_, longCert, longKey := generateTrustedTestCAAndLeaf(t, []string{"other.example.com", "san.example.com"}, now.Add(-30*24*time.Hour), now.Add(60*24*time.Hour))
	_ = os.WriteFile(filepath.Join(dir, "san.example.com.crt"), shortCert, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "san.example.com.key"), shortKey, 0o600)
	_ = os.WriteFile(filepath.Join(dir, "other.example.com.crt"), longCert, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "other.example.com.key"), longKey, 0o600)

	inv := NewCertInventory(dir, nil)
	cp, _, leaf, _, ok := inv.BestManualCert("san.example.com", now)
	if !ok || !strings.HasSuffix(cp, "other.example.com.crt") || leaf.NotAfter.Sub(now) < 50*24*time.Hour {
		t.Fatalf("expected 60d SAN cert to beat 1d host cert, got ok=%v path=%s", ok, cp)
	}

	// Key-first combined PEM parses cleanly.
	combined := append(append([]byte(nil), longKey...), '\n')
	combined = append(combined, longCert...)
	if _, err := parseAndVerifyKeyPair(combined, longKey, now); err != nil {
		t.Fatalf("expected key-first combined PEM to parse, got %v", err)
	}

	// A4 helper returns false when no candidate path exists.
	if _, found := detectSystemCABundleFrom([]string{filepath.Join(dir, "nope1.crt"), filepath.Join(dir, "nope2.crt")}); found {
		t.Fatal("expected found=false for missing CA bundle candidates")
	}
}
