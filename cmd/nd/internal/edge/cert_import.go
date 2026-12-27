package edge

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultManualCertRenewWindow is the remaining lifetime threshold below which
// an imported manual certificate is considered near-expiry so ACME takes over.
const DefaultManualCertRenewWindow = 30 * 24 * time.Hour

// DiscoveredCert represents a valid certificate+key pair found in proxy storage.
type DiscoveredCert struct {
	Host      string
	CertPEM   []byte
	KeyPEM    []byte
	NotBefore time.Time
	NotAfter  time.Time
	Issuer    string
	Leaf      *x509.Certificate
}

// ImportedCert records a certificate pair written to the target engine's manual
// certificate directory (/etc/<engine>/nd-edge/certs/).
type ImportedCert struct {
	Host      string    `json:"host"`
	CertPath  string    `json:"cert_path"`
	KeyPath   string    `json:"key_path"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
	Issuer    string    `json:"issuer"`
}

// DiscoverCaddyHostCerts scans searchDirs (such as Caddy's certificate store
// and /etc/caddy) for valid, non-expired <host>.crt + <host>.key pairs.
func DiscoverCaddyHostCerts(searchDirs []string, now time.Time) ([]DiscoveredCert, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	byHost := make(map[string]DiscoveredCert)
	seenDirs := make(map[string]struct{}, len(searchDirs))

	for _, rawDir := range searchDirs {
		dir := strings.TrimSpace(rawDir)
		if dir == "" {
			continue
		}
		cleanDir := filepath.Clean(dir)
		if _, seen := seenDirs[cleanDir]; seen {
			continue
		}
		seenDirs[cleanDir] = struct{}{}

		info, err := os.Stat(cleanDir)
		if err != nil || !info.IsDir() {
			continue
		}

		walkErr := filepath.WalkDir(cleanDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(strings.ToLower(name), ".crt") {
				return nil
			}
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			keyPath := filepath.Join(filepath.Dir(path), stem+".key")
			if _, statErr := os.Stat(keyPath); statErr != nil {
				return nil
			}

			certPEM, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			keyPEM, err := os.ReadFile(keyPath)
			if err != nil {
				return nil
			}
			leaf, err := parseAndVerifyKeyPair(certPEM, keyPEM, now)
			if err != nil {
				return nil
			}

			hosts := matchedHostsForCert(stem, leaf)
			for _, host := range hosts {
				existing, ok := byHost[host]
				if !ok || leaf.NotAfter.After(existing.NotAfter) {
					byHost[host] = DiscoveredCert{
						Host:      host,
						CertPEM:   certPEM,
						KeyPEM:    keyPEM,
						NotBefore: leaf.NotBefore.UTC(),
						NotAfter:  leaf.NotAfter.UTC(),
						Issuer:    leafIssuerName(leaf),
						Leaf:      leaf,
					}
				}
			}
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	}

	out := make([]DiscoveredCert, 0, len(byHost))
	for _, dc := range byHost {
		out = append(out, dc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out, nil
}

// ImportCaddyCertsToDir discovers valid Caddy certificates from caddyCertsDir
// and caddyEtcDir and writes <host>.crt (0644) and <host>.key (0600) into
// targetCertsDir.
func ImportCaddyCertsToDir(caddyCertsDir, caddyEtcDir, targetCertsDir string, now time.Time) ([]ImportedCert, error) {
	if strings.TrimSpace(targetCertsDir) == "" {
		return nil, errors.New("target certificate directory is required")
	}
	var search []string
	if caddyCertsDir != "" {
		search = append(search, filepath.Join(caddyCertsDir, "certificates"), caddyCertsDir)
	}
	if caddyEtcDir != "" {
		search = append(search, caddyEtcDir)
	}

	discovered, err := DiscoverCaddyHostCerts(search, now)
	if err != nil {
		return nil, fmt.Errorf("discover caddy certs: %w", err)
	}
	if len(discovered) == 0 {
		return nil, nil
	}

	if err := os.MkdirAll(targetCertsDir, 0o750); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", targetCertsDir, err)
	}

	imported := make([]ImportedCert, 0, len(discovered))
	for _, dc := range discovered {
		if _, verr := NormalizeAndValidateHost(dc.Host, ""); verr != nil {
			continue
		}
		certPath := filepath.Join(targetCertsDir, dc.Host+".crt")
		keyPath := filepath.Join(targetCertsDir, dc.Host+".key")
		if err := WriteFileAtomic(certPath, dc.CertPEM, 0o644); err != nil {
			return nil, fmt.Errorf("write imported cert %s: %w", certPath, err)
		}
		if err := WriteFileAtomic(keyPath, dc.KeyPEM, 0o600); err != nil {
			return nil, fmt.Errorf("write imported key %s: %w", keyPath, err)
		}
		imported = append(imported, ImportedCert{
			Host:      dc.Host,
			CertPath:  certPath,
			KeyPath:   keyPath,
			NotBefore: dc.NotBefore,
			NotAfter:  dc.NotAfter,
			Issuer:    dc.Issuer,
		})
	}
	return imported, nil
}

// LoadUsableManualCert checks whether targetCertsDir/<host>.{crt,key} exists,
// matches host, forms a valid X.509 key pair, and has more than renewWindow
// remaining before expiry.
func LoadUsableManualCert(certsDir, host string, now time.Time, renewWindow time.Duration) (certPath, keyPath string, leaf *x509.Certificate, ok bool) {
	if strings.TrimSpace(certsDir) == "" {
		return "", "", nil, false
	}
	normHost, verr := NormalizeAndValidateHost(host, "")
	if verr != nil {
		return "", "", nil, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if renewWindow < 0 {
		renewWindow = 0
	}

	certPath = filepath.Join(certsDir, normHost+".crt")
	keyPath = filepath.Join(certsDir, normHost+".key")

	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return "", "", nil, false
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return "", "", nil, false
	}
	parsed, err := parseAndVerifyKeyPair(certPEM, keyPEM, now)
	if err != nil {
		return "", "", nil, false
	}
	if parsed.VerifyHostname(normHost) != nil {
		return "", "", nil, false
	}
	if parsed.NotAfter.Sub(now) <= renewWindow {
		return "", "", nil, false
	}
	return certPath, keyPath, parsed, true
}

// LoadFallbackManualCert returns a key-matched, hostname-valid manual certificate
// for host so Angie can keep serving it during the renewal window while issuing a
// replacement ACME certificate in the background. Trust is used to rank candidates
// (returned as trusted), never to hard-reject a valid leaf-only, Cloudflare Origin
// CA, or expired cert when the replacement ACME store is not yet ready.
func LoadFallbackManualCert(certsDir, host string, now time.Time, rootCAs *x509.CertPool) (certPath, keyPath string, leaf *x509.Certificate, ok bool) {
	certPath, keyPath, leaf, _, ok = LoadBestManualCert(certsDir, host, now, rootCAs)
	return certPath, keyPath, leaf, ok
}

// CertInventory indexes all parseable certificate/key pairs in a manual certs
// directory once per render so multi-host renders run in O(certs + hosts)
// instead of rescanning the directory for every host (M1).
type CertInventory struct {
	roots     *x509.CertPool
	byHost    map[string][]certInventoryEntry
	wildcards []certInventoryEntry
	byStem    map[string][]certInventoryEntry
	all       []certInventoryEntry
}

type certInventoryEntry struct {
	certPath string
	keyPath  string
	certPEM  []byte
	leaf     *x509.Certificate
	stem     string
}

// NewCertInventory scans certsDir once and parses every valid or expired
// <stem>.crt + <stem>.key pair. Chain verification roots are loaded once.
func NewCertInventory(certsDir string, rootCAs *x509.CertPool) *CertInventory {
	inv := &CertInventory{
		roots:  rootCAs,
		byHost: make(map[string][]certInventoryEntry),
		byStem: make(map[string][]certInventoryEntry),
	}
	if strings.TrimSpace(certsDir) == "" {
		return inv
	}
	if inv.roots == nil {
		inv.roots, _ = x509.SystemCertPool()
	}
	entries, err := os.ReadDir(certsDir)
	if err != nil {
		return inv
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".crt") {
			continue
		}
		stem := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		cp := filepath.Join(certsDir, e.Name())
		kp := filepath.Join(certsDir, stem+".key")
		certPEM, err := os.ReadFile(cp)
		if err != nil {
			continue
		}
		keyPEM, err := os.ReadFile(kp)
		if err != nil {
			continue
		}
		parsed, err := parseKeyPairIgnoreExpiry(certPEM, keyPEM)
		if err != nil {
			continue
		}
		ent := certInventoryEntry{
			certPath: cp,
			keyPath:  kp,
			certPEM:  certPEM,
			leaf:     parsed,
			stem:     strings.ToLower(stem),
		}
		inv.all = append(inv.all, ent)
		inv.byStem[ent.stem] = append(inv.byStem[ent.stem], ent)
		indexed := false
		for _, dns := range parsed.DNSNames {
			d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(dns)), ".")
			if d == "" {
				continue
			}
			indexed = true
			if strings.HasPrefix(d, "*.") {
				inv.wildcards = append(inv.wildcards, ent)
			} else {
				inv.byHost[d] = append(inv.byHost[d], ent)
			}
		}
		if !indexed && parsed.Subject.CommonName != "" {
			cn := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(parsed.Subject.CommonName)), ".")
			if strings.HasPrefix(cn, "*.") {
				inv.wildcards = append(inv.wildcards, ent)
			} else if cn != "" {
				inv.byHost[cn] = append(inv.byHost[cn], ent)
			}
		}
	}
	return inv
}

// BestManualCert finds the highest-ranked key-matched, hostname-covering manual
// cert for host across both <host>.crt and multi-SAN/wildcard certs.
// Ranking: valid+trusted (latest expiry) > valid+untrusted (latest expiry) >
// expired (latest expiry).
func (inv *CertInventory) BestManualCert(host string, now time.Time) (certPath, keyPath string, leaf *x509.Certificate, trusted, ok bool) {
	if inv == nil || len(inv.all) == 0 {
		return "", "", nil, false, false
	}
	normHost, verr := NormalizeAndValidateHost(host, "")
	if verr != nil {
		return "", "", nil, false, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	type candidate struct {
		ent     certInventoryEntry
		valid   bool
		trusted bool
	}
	better := func(a, b candidate) bool {
		if a.valid != b.valid {
			return a.valid
		}
		if a.trusted != b.trusted {
			return a.trusted
		}
		return a.ent.leaf.NotAfter.After(b.ent.leaf.NotAfter)
	}

	seen := make(map[string]struct{})
	var best candidate
	var haveBest bool
	consider := func(ent certInventoryEntry) {
		if _, dup := seen[ent.certPath]; dup {
			return
		}
		seen[ent.certPath] = struct{}{}
		if ent.leaf.VerifyHostname(normHost) != nil {
			return
		}
		valid := !now.Before(ent.leaf.NotBefore) && now.Before(ent.leaf.NotAfter)
		tr := valid && verifyCertChainForHost(ent.certPEM, ent.leaf, normHost, now, inv.roots)
		c := candidate{ent: ent, valid: valid, trusted: tr}
		if !haveBest || better(c, best) {
			best = c
			haveBest = true
		}
	}

	for _, ent := range inv.byHost[normHost] {
		consider(ent)
	}
	for _, ent := range inv.byStem[normHost] {
		consider(ent)
	}
	for _, ent := range inv.wildcards {
		consider(ent)
	}
	if !haveBest {
		return "", "", nil, false, false
	}
	return best.ent.certPath, best.ent.keyPath, best.ent.leaf, best.trusted, true
}

// UsableManualCert returns the longest-lived valid manual cert covering host
// that has more than renewWindow remaining before expiry.
func (inv *CertInventory) UsableManualCert(host string, now time.Time, renewWindow time.Duration) (certPath, keyPath string, leaf *x509.Certificate, ok bool) {
	if inv == nil || len(inv.all) == 0 {
		return "", "", nil, false
	}
	normHost, verr := NormalizeAndValidateHost(host, "")
	if verr != nil {
		return "", "", nil, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if renewWindow < 0 {
		renewWindow = 0
	}
	seen := make(map[string]struct{})
	var best certInventoryEntry
	var haveBest bool
	consider := func(ent certInventoryEntry) {
		if _, dup := seen[ent.certPath]; dup {
			return
		}
		seen[ent.certPath] = struct{}{}
		if ent.leaf.VerifyHostname(normHost) != nil {
			return
		}
		if now.Before(ent.leaf.NotBefore) || !now.Before(ent.leaf.NotAfter) {
			return
		}
		if ent.leaf.NotAfter.Sub(now) <= renewWindow {
			return
		}
		if !haveBest || ent.leaf.NotAfter.After(best.leaf.NotAfter) {
			best = ent
			haveBest = true
		}
	}
	for _, ent := range inv.byHost[normHost] {
		consider(ent)
	}
	for _, ent := range inv.byStem[normHost] {
		consider(ent)
	}
	for _, ent := range inv.wildcards {
		consider(ent)
	}
	if !haveBest {
		return "", "", nil, false
	}
	return best.certPath, best.keyPath, best.leaf, true
}

// LoadBestManualCert finds the best key-matched, hostname-covering manual cert
// in certsDir for host without rejecting on chain trust or expiry (C1/C2).
// Ranking: trusted+valid (latest expiry) > untrusted+valid (latest expiry) >
// expired (latest expiry). Never returns an empty pair if any key-matched cert
// covering host exists on disk.
func LoadBestManualCert(certsDir, host string, now time.Time, rootCAs *x509.CertPool) (certPath, keyPath string, leaf *x509.Certificate, trusted, ok bool) {
	return NewCertInventory(certsDir, rootCAs).BestManualCert(host, now)
}

func parseKeyPairIgnoreExpiry(certPEM, keyPEM []byte) (*x509.Certificate, error) {
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, err
	}
	rest := certPEM
	for len(rest) > 0 {
		block, next := pem.Decode(rest)
		rest = next
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		return x509.ParseCertificate(block.Bytes)
	}
	return nil, errors.New("missing CERTIFICATE PEM block")
}

// loadAngieACMECert reads and parses <certsDir>/<lowercase zoneID>/certificate.pem
// + private.key without checking hostname coverage.
func loadAngieACMECert(certsDir, zoneID string, now time.Time, rootCAs *x509.CertPool) (*x509.Certificate, []byte, bool) {
	if strings.TrimSpace(certsDir) == "" || strings.TrimSpace(zoneID) == "" {
		return nil, nil, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	dir := filepath.Join(certsDir, strings.ToLower(strings.TrimSpace(zoneID)))
	certPEM, err := os.ReadFile(filepath.Join(dir, "certificate.pem"))
	if err != nil || len(certPEM) == 0 {
		return nil, nil, false
	}
	keyPEM, err := os.ReadFile(filepath.Join(dir, "private.key"))
	if err != nil || len(keyPEM) == 0 {
		return nil, nil, false
	}
	leaf, err := parseAndVerifyKeyPair(certPEM, keyPEM, now)
	if err != nil {
		return nil, nil, false
	}
	if rootCAs != nil {
		if !verifyCertChainForHost(certPEM, leaf, "", now, rootCAs) {
			return nil, nil, false
		}
	}
	return leaf, certPEM, true
}

// FindReadyAngieACMEStore checks candidateClientIDs in order (e.g. primary ID
// followed by legacy "<id>_0") and returns the first Angie http_acme store dir
// whose certificate.pem + private.key is valid, non-expired, and covers all hosts.
func FindReadyAngieACMEStore(certsDir string, candidateClientIDs []string, hosts []string, now time.Time, rootCAs *x509.CertPool) (string, bool) {
	id, _, ok := FindReadyAngieACMEStoreWithLeaf(certsDir, candidateClientIDs, hosts, now, rootCAs)
	return id, ok
}

// FindReadyAngieACMEStoreWithLeaf returns the valid Angie http_acme store ID
// and parsed leaf certificate covering every host in hosts.
func FindReadyAngieACMEStoreWithLeaf(certsDir string, candidateClientIDs []string, hosts []string, now time.Time, rootCAs *x509.CertPool) (string, *x509.Certificate, bool) {
	if len(hosts) == 0 {
		return "", nil, false
	}
	for _, cid := range candidateClientIDs {
		id := strings.TrimSpace(cid)
		if id == "" {
			continue
		}
		leaf, certPEM, ok := loadAngieACMECert(certsDir, id, now, rootCAs)
		if !ok {
			continue
		}
		allOK := true
		for _, host := range hosts {
			normHost, verr := NormalizeAndValidateHost(host, "")
			if verr != nil || leaf.VerifyHostname(normHost) != nil {
				allOK = false
				break
			}
		}
		if !allOK {
			continue
		}
		if rootCAs != nil && !verifyCertChainForHost(certPEM, leaf, hosts[0], now, rootCAs) {
			continue
		}
		return id, leaf, true
	}
	return "", nil, false
}

// FindBestCoveringAngieACMEStore evaluates candidateClientIDs and selects the
// valid store covering the most hosts in targetHosts (tie-break: earlier
// candidate ID, then latest NotAfter). This prevents losing a valid ACME cert
// when adding a new host or toggling www on a legacy "_0" store (H-C, M3).
func FindBestCoveringAngieACMEStore(certsDir string, candidateClientIDs []string, targetHosts []string, now time.Time, rootCAs *x509.CertPool) (storeID string, leaf *x509.Certificate, covered map[string]bool, ok bool) {
	if len(targetHosts) == 0 {
		return "", nil, nil, false
	}
	bestCount := 0
	var bestLeaf *x509.Certificate
	var bestID string
	var bestCovered map[string]bool

	for _, cid := range candidateClientIDs {
		id := strings.TrimSpace(cid)
		if id == "" {
			continue
		}
		candLeaf, certPEM, valid := loadAngieACMECert(certsDir, id, now, rootCAs)
		if !valid {
			continue
		}
		cov := make(map[string]bool)
		var firstCovered string
		for _, host := range targetHosts {
			normHost, verr := NormalizeAndValidateHost(host, "")
			if verr != nil || candLeaf.VerifyHostname(normHost) != nil {
				continue
			}
			cov[host] = true
			if firstCovered == "" {
				firstCovered = normHost
			}
		}
		if len(cov) == 0 {
			continue
		}
		if rootCAs != nil && firstCovered != "" && !verifyCertChainForHost(certPEM, candLeaf, firstCovered, now, rootCAs) {
			continue
		}
		if len(cov) > bestCount || (len(cov) == bestCount && bestLeaf != nil && candLeaf.NotAfter.After(bestLeaf.NotAfter)) {
			bestCount = len(cov)
			bestID = id
			bestLeaf = candLeaf
			bestCovered = cov
		}
	}
	if bestCount == 0 {
		return "", nil, nil, false
	}
	return bestID, bestLeaf, bestCovered, true
}

// IsAngieACMECertReady reports whether Angie's http_acme store contains a valid,
// non-expired, key-matched certificate at <certsDir>/<lowercase zoneID>/certificate.pem
// that covers every host in hosts. It rejects 0-byte placeholders and never matches
// certificates stored under another client's directory.
func IsAngieACMECertReady(certsDir, zoneID string, hosts []string, now time.Time, rootCAs *x509.CertPool) bool {
	if _, _, ok := FindReadyAngieACMEStoreWithLeaf(certsDir, []string{zoneID}, hosts, now, rootCAs); ok {
		return true
	}
	return false
}

func verifyCertChainForHost(certPEM []byte, leaf *x509.Certificate, host string, now time.Time, rootCAs *x509.CertPool) bool {
	if leaf == nil {
		return false
	}
	if host != "" && leaf.VerifyHostname(host) != nil {
		return false
	}
	roots := rootCAs
	if roots == nil {
		var err error
		roots, err = x509.SystemCertPool()
		if err != nil || roots == nil {
			return false
		}
	}
	intermediates := x509.NewCertPool()
	rest := certPEM
	first := true
	for len(rest) > 0 {
		block, next := pem.Decode(rest)
		rest = next
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if first {
			first = false
			continue
		}
		if c, err := x509.ParseCertificate(block.Bytes); err == nil {
			intermediates.AddCert(c)
		}
	}
	_, err := leaf.Verify(x509.VerifyOptions{
		DNSName:       host,
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now,
	})
	return err == nil
}

// ComputeCertFilesHash returns a deterministic SHA-256 hex digest covering the
// contents of the referenced certificate/key files so in-place replacements at
// the same path invalidate the applier's no-op check and trigger a proxy reload.
func ComputeCertFilesHash(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(paths))
	uniq := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		uniq = append(uniq, p)
	}
	if len(uniq) == 0 {
		return ""
	}
	sort.Strings(uniq)
	h := sha256.New()
	for _, p := range uniq {
		h.Write([]byte(p))
		h.Write([]byte{0})
		data, err := os.ReadFile(p)
		if err != nil {
			h.Write([]byte("MISSING"))
		} else {
			sum := sha256.Sum256(data)
			h.Write(sum[:])
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func parseAndVerifyKeyPair(certPEM, keyPEM []byte, now time.Time) (*x509.Certificate, error) {
	leaf, err := parseKeyPairIgnoreExpiry(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errors.New("certificate is expired or not yet valid")
	}
	return leaf, nil
}

func matchedHostsForCert(stem string, leaf *x509.Certificate) []string {
	if norm, verr := NormalizeAndValidateHost(stem, ""); verr == nil {
		if leaf.VerifyHostname(norm) == nil {
			return []string{norm}
		}
	}
	var out []string
	seen := make(map[string]struct{})
	for _, dnsName := range leaf.DNSNames {
		if norm, verr := NormalizeAndValidateHost(dnsName, ""); verr == nil {
			if _, ok := seen[norm]; !ok {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
	}
	sort.Strings(out)
	return out
}

func leafIssuerName(leaf *x509.Certificate) string {
	if leaf == nil {
		return ""
	}
	if leaf.Issuer.CommonName != "" {
		return leaf.Issuer.CommonName
	}
	if len(leaf.Issuer.Organization) > 0 {
		return leaf.Issuer.Organization[0]
	}
	return leaf.Issuer.String()
}
