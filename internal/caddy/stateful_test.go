package caddy

import (
	"reflect"
	"strings"
	"testing"
)

func TestStatefulServices(t *testing.T) {
	compose := []byte(`
services:
  app:
    build: .
    volumes: [uploads:/app/uploads]
  db:
    image: ${PG_IMAGE:-postgres:16-alpine}
    volumes:
      - pgdata:/var/lib/postgresql/data
  cache:
    image: docker.io/library/redis:7@sha256:abc
    volumes:
      - type: volume
        source: redisdata
        target: /data
  scratch:
    image: mysql:8
  readonly_db:
    image: postgres:16
    volumes: ["./ro:/var/lib/postgresql/data:ro"]
  tmpfs_cache:
    image: redis:7
    volumes:
      - type: tmpfs
        target: /data
  bound:
    image: mariadb:11
    volumes: ["./data:/var/lib/mysql"]
  custom_build_db:
    build: ./postgres
    volumes: ["./pg:/var/lib/postgresql/data"]
  replica:
    image: postgres:16
    volumes: [replica:/var/lib/postgresql/data]
    labels: {nd.stateful: "false"}
  custom:
    image: ghcr.io/me/ledger:1
    volumes: [ledger:/data]
    labels: ["nd.stateful=true"]
volumes: {uploads: {}, pgdata: {}, redisdata: {}, replica: {}, ledger: {}}
`)
	got := StatefulServices(compose)
	want := []string{"bound", "cache", "custom", "custom_build_db", "db"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("StatefulServices = %v, want %v", got, want)
	}
	if StatefulServices([]byte("not: [yaml")) != nil {
		t.Fatal("bad yaml must give nil")
	}
}

func TestGenerateSlotMergedCompose_StatefulStopGracePeriod(t *testing.T) {
	base := []byte(`
services:
  web:
    image: node:20-alpine
  db:
    image: postgres:16-alpine
    volumes:
      - pgdata:/var/lib/postgresql/data
  redis:
    image: redis:7-alpine
    stop_grace_period: 15s
    volumes:
      - redisdata:/data
volumes:
  pgdata: {}
  redisdata: {}
`)
	merged, _, err := GenerateSlotMergedCompose(base, "demo-blue", "blue", nil, "", "", nil)
	if err != nil {
		t.Fatalf("GenerateSlotMergedCompose failed: %v", err)
	}
	s := string(merged)
	if !strings.Contains(s, "stop_grace_period: 60s") {
		t.Fatalf("expected default stop_grace_period: 60s for stateful db, got:\n%s", s)
	}
	if !strings.Contains(s, "stop_grace_period: 15s") {
		t.Fatalf("expected explicit stop_grace_period: 15s to be preserved, got:\n%s", s)
	}
}
