package caddy

import (
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Blue/green deploys start the new slot next to the old one. Named volumes are shared by both
// slots (see normalizeNamedVolumes), so a database service would run twice on the same data
// directory. Postgres, MySQL and friends cannot detect that across containers (each sees itself
// as PID 1 and treats the other's lock file as stale), and the two instances corrupt the files.
// Such services must only ever run once.

// statefulImages are image names (last path segment, without tag) of servers that own their
// data directory and must never run twice on it.
var statefulImages = map[string]bool{
	"postgres": true, "postgis": true, "timescaledb": true, "timescaledb-ha": true, "pgvector": true,
	"mysql": true, "mariadb": true, "percona": true, "percona-server": true,
	"mongo": true, "mongodb": true, "mongodb-community-server": true,
	"redis": true, "redis-stack": true, "redis-stack-server": true, "valkey": true, "keydb": true, "dragonfly": true,
	"elasticsearch": true, "opensearch": true, "meilisearch": true, "typesense": true,
	"clickhouse-server": true, "clickhouse": true, "influxdb": true, "questdb": true,
	"cockroach": true, "couchdb": true, "neo4j": true, "cassandra": true, "scylla": true,
	"rabbitmq": true, "nats": true, "minio": true, "qdrant": true, "weaviate": true, "milvus": true,
	"etcd": true, "zookeeper": true, "kafka": true, "surrealdb": true,
}

// StatefulLabel lets a compose service say what it is: "true" forces single-instance handling,
// "false" opts a service out (for example a read replica or a cache that may run twice).
const StatefulLabel = "nd.stateful"

// StatefulServices lists the services of a compose file that keep their data in persistent
// storage (named volumes or writable host bind mounts) and must not run in two slots at once.
// Unparsable input yields nil.
func StatefulServices(compose []byte) []string {
	var doc map[string]interface{}
	if err := yaml.Unmarshal(compose, &doc); err != nil || doc == nil {
		return nil
	}
	services, ok := toStringMap(doc["services"])
	if !ok {
		return nil
	}
	var out []string
	for name, raw := range services {
		svc, ok := toStringMap(raw)
		if !ok {
			continue
		}
		if isStatefulService(svc) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func isStatefulService(svc map[string]interface{}) bool {
	switch strings.ToLower(serviceLabel(svc, StatefulLabel)) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	}
	return (statefulImage(svc["image"]) && hasPersistentVolume(svc)) || hasStatefulDataMount(svc)
}

func unwrapEnvDefault(s string) string {
	for strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && len(s) > 3 {
		inner := s[2 : len(s)-1]
		if idx := strings.Index(inner, ":-"); idx >= 0 {
			s = strings.TrimSpace(inner[idx+2:])
			continue
		}
		if idx := strings.Index(inner, "-"); idx >= 0 {
			s = strings.TrimSpace(inner[idx+1:])
			continue
		}
		break
	}
	return s
}

func statefulImage(raw interface{}) bool {
	img, _ := raw.(string)
	img = strings.ToLower(strings.TrimSpace(unwrapEnvDefault(strings.TrimSpace(img))))
	if img == "" {
		return false
	}
	if at := strings.IndexByte(img, '@'); at >= 0 {
		img = img[:at]
	}
	if slash := strings.LastIndexByte(img, '/'); slash >= 0 {
		img = img[slash+1:]
	}
	if colon := strings.IndexByte(img, ':'); colon >= 0 {
		img = img[:colon]
	}
	return statefulImages[img]
}

var statefulDataPaths = []string{
	"/var/lib/postgresql",
	"/var/lib/mysql",
	"/data/db",
	"/var/lib/redis",
	"/var/lib/clickhouse",
	"/var/lib/rabbitmq",
	"/usr/share/elasticsearch/data",
	"/var/lib/opensearch",
	"/var/lib/minio",
	"/qdrant/storage",
	"/var/lib/neo4j/data",
}

func isReadOnlyMountOpts(opts string) bool {
	for _, tok := range strings.Split(strings.ToLower(opts), ",") {
		if strings.TrimSpace(tok) == "ro" {
			return true
		}
	}
	return false
}

func parseVolumeEntry(raw interface{}) (src, dst string, persistent, readOnly bool) {
	switch m := raw.(type) {
	case string:
		parts := strings.Split(m, ":")
		if len(parts) < 2 {
			return "", "", false, false
		}
		if len(parts) >= 3 && !strings.Contains(parts[len(parts)-1], "/") {
			readOnly = isReadOnlyMountOpts(parts[len(parts)-1])
			dst = strings.TrimSpace(parts[len(parts)-2])
			src = strings.TrimSpace(strings.Join(parts[:len(parts)-2], ":"))
		} else {
			src = strings.TrimSpace(parts[0])
			dst = strings.TrimSpace(parts[1])
		}
		if src == "" || dst == "" {
			return "", "", false, readOnly
		}
		return src, dst, !readOnly, readOnly
	case map[string]interface{}:
		t := strings.ToLower(strings.TrimSpace(stringVal(m["type"])))
		if t == "tmpfs" || t == "npipe" {
			return "", "", false, false
		}
		src = strings.TrimSpace(stringVal(m["source"]))
		dst = strings.TrimSpace(stringVal(m["target"]))
		if ro, ok := m["read_only"].(bool); ok && ro {
			readOnly = true
		}
		if (t == "" || t == "volume" || t == "bind") && src != "" && !readOnly {
			return src, dst, true, false
		}
		return src, dst, false, readOnly
	}
	return "", "", false, false
}

func stringVal(v interface{}) string {
	s, _ := v.(string)
	return s
}

// hasPersistentVolume reports whether the service mounts a writable named volume or bind mount
// (ignoring read-only mounts and tmpfs).
func hasPersistentVolume(svc map[string]interface{}) bool {
	list, _ := svc["volumes"].([]interface{})
	for _, v := range list {
		if _, _, persistent, _ := parseVolumeEntry(v); persistent {
			return true
		}
	}
	return false
}

// hasStatefulDataMount catches custom build: DB services whose image field is absent but that
// mount a well-known stateful database directory read-write.
func hasStatefulDataMount(svc map[string]interface{}) bool {
	list, _ := svc["volumes"].([]interface{})
	for _, v := range list {
		_, dst, persistent, _ := parseVolumeEntry(v)
		if !persistent || dst == "" {
			continue
		}
		cleanDst := strings.TrimRight(strings.ToLower(strings.TrimSpace(dst)), "/")
		for _, prefix := range statefulDataPaths {
			if cleanDst == prefix || strings.HasPrefix(cleanDst, prefix+"/") {
				return true
			}
		}
	}
	return false
}

func serviceLabel(svc map[string]interface{}, key string) string {
	switch l := svc["labels"].(type) {
	case map[string]interface{}:
		if v, ok := l[key]; ok {
			s, _ := v.(string)
			if b, isBool := v.(bool); isBool {
				if b {
					return "true"
				}
				return "false"
			}
			return strings.TrimSpace(s)
		}
	case []interface{}:
		for _, e := range l {
			s, _ := e.(string)
			if k, v, ok := strings.Cut(s, "="); ok && strings.TrimSpace(k) == key {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}
