package handlers

import (
	"context"
	"testing"
	"time"
)

func TestCachedOriginCAReusesGoodAndStaleOnTransientFailure(t *testing.T) {
	var p Panel
	t0 := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	calls := 0
	fetchOK := func(context.Context) (string, string, string) {
		calls++
		return "PEM-1\n", "sha-1", "ok"
	}
	fetchFail := func(context.Context) (string, string, string) {
		calls++
		return "", "", "missing"
	}

	pem, sha, st := p.cachedOriginCA(context.Background(), t0, fetchOK)
	if st != "ok" || pem != "PEM-1\n" || sha != "sha-1" || calls != 1 {
		t.Fatalf("initial fetch mismatch: st=%s pem=%q sha=%q calls=%d", st, pem, sha, calls)
	}

	// Within 60s TTL: must hit cache without calling fetch.
	pem, sha, st = p.cachedOriginCA(context.Background(), t0.Add(30*time.Second), fetchFail)
	if st != "ok" || sha != "sha-1" || calls != 1 {
		t.Fatalf("expected cache hit within TTL: st=%s sha=%q calls=%d", st, sha, calls)
	}

	// After 60s TTL, transient failure within 10m stale window must preserve last-good CA.
	pem, sha, st = p.cachedOriginCA(context.Background(), t0.Add(2*time.Minute), fetchFail)
	if st != "ok" || pem != "PEM-1\n" || sha != "sha-1" || calls != 2 {
		t.Fatalf("expected stale-good CA reused during transient failure: st=%s sha=%q calls=%d", st, sha, calls)
	}

	// Past 10m stale window: returns missing.
	_, _, st = p.cachedOriginCA(context.Background(), t0.Add(15*time.Minute), fetchFail)
	if st != "missing" || calls != 3 {
		t.Fatalf("expected missing after stale window expired: st=%s calls=%d", st, calls)
	}
}
