package edge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	certIssuingTimeout     = 15 * time.Minute
	certRenewWarnWindow    = 14 * 24 * time.Hour
	defaultTLSProbeTarget  = "127.0.0.1:443"
	DefaultAngieErrorLog   = "/var/log/angie/error.log"
	angieErrorLogTailBytes = 1024 * 1024
)

var (
	reCAAToken = regexp.MustCompile(`\bcaa\b`)
	reDNSError = regexp.MustCompile(`\b(nxdomain|servfail|no valid a records|dns problem|dns:|lookup\s+\S+:)\b`)
)

// CertProbe verifies locally served TLS certificates via 127.0.0.1:443 SNI
// and inspects proxy logs when issuance stalls > 15m (§3.7).
type CertProbe struct {
	TargetAddr        string
	RootCAs           *x509.CertPool
	Systemd           SystemdRunner
	DialTimout        time.Duration
	RenewWarnWindow   time.Duration
	CertsDir          string
	ManualCertsDir    string
	AngieErrorLogPath string
}

// NewCertProbe builds a CertProbe using system root CAs by default.
func NewCertProbe(certsDir string, systemd SystemdRunner) *CertProbe {
	return &CertProbe{
		TargetAddr: defaultTLSProbeTarget,
		Systemd:    systemd,
		DialTimout: 4 * time.Second,
		CertsDir:   certsDir,
	}
}

// ProbeResult is the local TLS verification outcome for one host.
type ProbeResult struct {
	Valid       bool
	NotAfter    *time.Time
	Issuer      string
	RenewWarn   bool
	ErrDetail   string
}

// ProbeHost dials 127.0.0.1:443 with SNI=host and manually verifies the leaf
// certificate against RootCAs + hostname (§3.7).
func (p *CertProbe) ProbeHost(ctx context.Context, host string, now time.Time) ProbeResult {
	addr := p.TargetAddr
	if addr == "" {
		addr = defaultTLSProbeTarget
	}
	timeout := p.DialTimout
	if timeout <= 0 {
		timeout = 4 * time.Second
	}

	d := &net.Dialer{Timeout: timeout}
	rawConn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return ProbeResult{ErrDetail: fmt.Sprintf("dial %s: %v", addr, err)}
	}

	tlsConn := tls.Client(rawConn, &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: true, // Leaf verified manually below per §3.7.
	})
	_ = tlsConn.SetDeadline(time.Now().Add(timeout))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = tlsConn.Close()
		return ProbeResult{ErrDetail: fmt.Sprintf("tls handshake: %v", err)}
	}
	state := tlsConn.ConnectionState()
	_ = tlsConn.Close()

	if len(state.PeerCertificates) == 0 {
		return ProbeResult{ErrDetail: "no peer certificate presented"}
	}

	leaf := state.PeerCertificates[0]
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}

	roots := p.RootCAs
	if roots == nil {
		roots, _ = x509.SystemCertPool()
	}

	verifyOpts := x509.VerifyOptions{
		DNSName:       host,
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
	}
	if _, err := leaf.Verify(verifyOpts); err != nil {
		return ProbeResult{ErrDetail: fmt.Sprintf("cert verify: %v", err)}
	}

	notAfter := leaf.NotAfter.UTC()
	issuer := leaf.Issuer.CommonName
	if len(leaf.Issuer.Organization) > 0 && issuer == "" {
		issuer = leaf.Issuer.Organization[0]
	}
	if issuer == "" {
		issuer = leaf.Issuer.String()
	}

	warnWindow := p.RenewWarnWindow
	if warnWindow <= 0 {
		warnWindow = certRenewWarnWindow
	}
	renewWarn := leaf.NotAfter.Sub(now) < warnWindow
	return ProbeResult{
		Valid:     true,
		NotAfter:  &notAfter,
		Issuer:    issuer,
		RenewWarn: renewWarn,
	}
}

// UpdateHostStatusFromProbe updates a single host's state (active / issuing /
// cert_error / dns_drift / cert_renew_overdue) using ProbeHost + >15m journalctl
// classification (§3.7).
func (p *CertProbe) UpdateHostStatusFromProbe(ctx context.Context, st *PanelState, host string, hasDNSDrift bool, driftDetail string, caMissing bool, now time.Time) HostStatus {
	res := p.ProbeHost(ctx, host, now)
	if res.Valid {
		delete(st.HostFirstIssuing, host)
		var details []string
		if res.RenewWarn {
			details = append(details, WarningCertRenewOverdue)
		}
		if caMissing {
			details = append(details, WarningOriginCAMissing)
		}
		state := StateActive
		if hasDNSDrift {
			state = StateDNSDrift
			if driftDetail != "" {
				details = append(details, driftDetail)
			}
		}
		hs := HostStatus{
			Host:         host,
			State:        state,
			Detail:       strings.Join(details, "; "),
			CertNotAfter: res.NotAfter,
			Issuer:       res.Issuer,
		}
		st.HostStates[host] = hs
		return hs
	}

	first, exists := st.HostFirstIssuing[host]
	if !exists || first.IsZero() {
		first = now
		st.HostFirstIssuing[host] = first
	}

	if now.Sub(first) > certIssuingTimeout {
		detail := p.classifyCertErrorFromJournal(ctx, host)
		if detail == "" {
			detail = res.ErrDetail
		}
		if caMissing {
			detail = appendWarning(detail, WarningOriginCAMissing)
		}
		hs := HostStatus{
			Host:   host,
			State:  StateCertError,
			Detail: detail,
		}
		st.HostStates[host] = hs
		return hs
	}

	detail := res.ErrDetail
	if hasDNSDrift {
		detail = appendWarning(detail, driftDetail)
	}
	if caMissing {
		detail = appendWarning(detail, WarningOriginCAMissing)
	}
	hs := HostStatus{
		Host:   host,
		State:  StateIssuing,
		Detail: detail,
	}
	st.HostStates[host] = hs
	return hs
}

// HasValidStoredCert checks manual imported certs, Caddy's cert storage, and
// Angie's ACME storage for an existing valid non-expired certificate for host
// (so admission throttle exempts renewals/re-adds, §3.4).
func (p *CertProbe) HasValidStoredCert(host string, now time.Time) bool {
	if p == nil {
		return false
	}
	if p.ManualCertsDir != "" {
		if _, _, _, ok := LoadUsableManualCert(p.ManualCertsDir, host, now, 0); ok {
			return true
		}
	}
	if p.CertsDir == "" {
		return false
	}
	certsRoot := filepath.Join(p.CertsDir, "certificates")
	found := false
	_ = filepath.WalkDir(certsRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		if d.Name() != host+".crt" {
			return nil
		}
		if certFileValidForHost(path, host, now) {
			found = true
		}
		return nil
	})
	if found {
		return true
	}

	// Angie http_acme stores certificates at <CertsDir>/<client_id>/certificate.pem.
	entries, err := os.ReadDir(p.CertsDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == "certificates" {
			continue
		}
		if certFileValidForHost(filepath.Join(p.CertsDir, e.Name(), "certificate.pem"), host, now) {
			return true
		}
	}
	return false
}

func certFileValidForHost(path, host string, now time.Time) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	if !now.After(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return false
	}
	if host != "" && cert.VerifyHostname(host) != nil {
		return false
	}
	return true
}

func (p *CertProbe) classifyCertErrorFromJournal(ctx context.Context, host string) string {
	if p.AngieErrorLogPath != "" {
		for _, logPath := range []string{p.AngieErrorLogPath, p.AngieErrorLogPath + ".1"} {
			if raw, err := readFileTail(logPath, angieErrorLogTailBytes); err == nil && len(raw) > 0 {
				if detail := ClassifyAngieErrorLog(raw, host); detail != "" {
					return detail
				}
			}
		}
	}
	if p.Systemd == nil {
		return ""
	}
	// Use 180m lookback so Angie/ACME 2-hour retry intervals are not missed.
	raw, err := p.Systemd.JournalCaddyErrors(ctx, "-180min")
	if err != nil || len(raw) == 0 {
		return ""
	}
	return ClassifyJournalEntries(raw, host)
}

func readFileTail(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	if size <= 0 {
		return nil, nil
	}
	var offset int64
	if size > maxBytes {
		offset = size - maxBytes
	}
	if _, err := f.Seek(offset, 0); err != nil {
		return nil, err
	}
	buf := make([]byte, size-offset)
	n, err := f.Read(buf)
	if err != nil && n == 0 {
		return nil, err
	}
	return buf[:n], nil
}

// ClassifyAngieErrorLog parses Angie http_acme error lines from
// /var/log/angie/error.log matching host (e.g.
// `ACME: ACME challenge failed, server returned: ... https://emwbd.site/.well-known/acme-challenge/...: 403, acme_client: "..."`)
// and returns a concise classified error summary.
func ClassifyAngieErrorLog(logBytes []byte, host string) string {
	hostLower := strings.ToLower(strings.TrimSpace(host))
	if hostLower == "" {
		return ""
	}
	var latest string
	sc := bufio.NewScanner(bytes.NewReader(logBytes))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.Contains(line, "ACME:") {
			continue
		}
		lower := strings.ToLower(line)
		// Match host in URL (http(s)://<host>/...) or literal domain boundary.
		if !strings.Contains(lower, "://"+hostLower+"/") &&
			!strings.Contains(lower, "://"+hostLower+":") &&
			!strings.Contains(lower, `"`+hostLower+`"`) &&
			!strings.Contains(lower, " "+hostLower+" ") {
			continue
		}
		if idx := strings.Index(line, "ACME:"); idx >= 0 {
			latest = strings.TrimSpace(line[idx:])
		} else {
			latest = line
		}
	}
	if latest == "" {
		return ""
	}
	return classifyACMEErrorText(latest)
}

func classifyACMEErrorText(latest string) string {
	lower := strings.ToLower(latest)
	switch {
	case strings.Contains(lower, ": 404") || strings.Contains(lower, " 404,"):
		return "challenge 404 (wrong IP or DNS not pointing to edge): " + truncateStr(latest, 200)
	case strings.Contains(lower, ": 403") || strings.Contains(lower, " 403,"):
		return "unauthorized/403 (WAF, bot rule, or proxy blocking challenge): " + truncateStr(latest, 200)
	case strings.Contains(lower, ": 521") || strings.Contains(lower, " 521,"):
		return "origin down/521 (Cloudflare cannot reach edge): " + truncateStr(latest, 200)
	case strings.Contains(lower, ": 525") || strings.Contains(lower, " 525,"):
		return "ssl handshake/525 (Cloudflare cannot complete TLS to edge): " + truncateStr(latest, 200)
	case strings.Contains(lower, "unauthorized"):
		return "unauthorized/403 (WAF, bot rule, or proxy blocking challenge): " + truncateStr(latest, 200)
	case strings.Contains(lower, "ratelimited") || strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many certificates"):
		return "rateLimited: " + truncateStr(latest, 200)
	case reCAAToken.MatchString(lower):
		return "caa: " + truncateStr(latest, 200)
	case reDNSError.MatchString(lower):
		return "dns/NXDOMAIN: " + truncateStr(latest, 200)
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "timeout: " + truncateStr(latest, 200)
	case strings.Contains(lower, "connection") || strings.Contains(lower, "refused"):
		return "connection: " + truncateStr(latest, 200)
	default:
		return truncateStr(latest, 240)
	}
}

// ClassifyJournalEntries parses `journalctl -u caddy -o json` lines where
// logger starts with "tls." and identifier == host, returning a classified
// ACME error summary (§3.7).
func ClassifyJournalEntries(journalJSONLines []byte, host string) string {
	type journalLine struct {
		Message string `json:"MESSAGE"`
	}
	type caddyLog struct {
		Logger     string `json:"logger"`
		Identifier string `json:"identifier"`
		Msg        string `json:"msg"`
		Error      string `json:"error"`
	}

	var latest string
	sc := bufio.NewScanner(bytes.NewReader(journalJSONLines))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var jl journalLine
		if err := json.Unmarshal([]byte(line), &jl); err == nil && jl.Message != "" {
			line = jl.Message
		}
		var cl caddyLog
		if err := json.Unmarshal([]byte(line), &cl); err != nil {
			continue
		}
		if !strings.HasPrefix(cl.Logger, "tls.") {
			continue
		}
		if !strings.EqualFold(cl.Identifier, host) {
			continue
		}
		combined := strings.TrimSpace(cl.Error + " " + cl.Msg)
		if combined != "" {
			latest = combined
		}
	}
	if latest == "" {
		return ""
	}
	return classifyACMEErrorText(latest)
}
