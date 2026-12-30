package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReplicaSourceConfig(t *testing.T) {
	const target = "mongodb://user:secret@shadow:21017,other:21017/?replicaSet=new"
	parse := func(uri string, extra ...string) config {
		t.Helper()
		args := []string{"-uri=" + uri, "-mirror-uri=" + target, "-listen=127.0.0.1:37017"}
		cfg, err := parseConfig(append(args, extra...), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	cfg := parse("mongodb://B:27018,a,b:27018/?replicaSet=old&directConnection=false")
	if cfg.setName != "old" || !slices.Equal(cfg.seeds, []string{"a:27017", "b:27018"}) || cfg.expose != cfg.listen ||
		cfg.mirror.Primary != "mongodb://a:27017,b:27018/?replicaSet=old" {
		t.Fatal("replica set, exposure or oplog identity mismatch")
	}
	reordered := parse("mongodb://a:27017,b:27018/?replicaSet=old", "-expose=proxy:47017")
	if cfg.mirror.Primary != reordered.mirror.Primary || reordered.expose != "proxy:47017" || reordered.allowMember("proxy:47017") {
		t.Fatal("seed order or exposure changed the identity")
	}
	if cfg.mirror.Primary == parse("mongodb://a,b:27018/?replicaSet=other").mirror.Primary ||
		cfg.mirror.Primary == parse("mongodb://a/?replicaSet=old").mirror.Primary {
		t.Fatal("set name and seeds must both belong to oplog identity")
	}
	if !cfg.allowMember("new-member:27017") || cfg.allowMember("localhost:37017") || cfg.allowMember("OTHER.:21017") {
		t.Fatal("incorrect discovery exclusions")
	}
	ip := parse("mongodb://[::1]:27018,[::1]/?replicaSet=legacy", "-listen=:0", "-expose=[::1]:47017")
	if !slices.Equal(ip.seeds, []string{"[::1]:27017", "[::1]:27018"}) {
		t.Fatal(ip.seeds)
	}
}

func TestMountedReplicaSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "relay.yaml")
	file := "uri: 'mongodb://n1,n2/?replicaSet=old'\nmirror-uri: mongodb://shadow\nlisten: ':37017'\nexpose: 'relay:47017'\n"
	if err := os.WriteFile(path, []byte(file), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]string{"-config", path}, io.Discard)
	if err != nil || cfg.expose != "relay:47017" || cfg.setName != "old" {
		t.Fatalf("mounted replica set configuration lost: %v", err)
	}
	cfg, err = parseConfig([]string{"-expose=other:37017", "-config", path}, io.Discard)
	if err != nil || cfg.expose != "other:37017" {
		t.Fatalf("explicit exposure did not win: %v", err)
	}
}

func TestReplicaSourceExclusions(t *testing.T) {
	args := []string{"-uri=mongodb://a,b/?replicaSet=old", "-listen=:37017", "-mirror-uri=mongodb://user:secret@shadow"}
	for _, opt := range []string{
		"-uri=mongodb://a,b", "-uri=mongodb://a,b/?replicaSet=", "-uri=mongodb://a,b/?replicaSet=x&replicaSet=y",
		"-uri=mongodb://a,b/?replicaSet=x&directConnection=true", "-uri=mongodb://a/?replicaSet=x&tls=true",
		"-uri=mongodb://user:secret@a,b/?replicaSet=x", "-uri=mongodb://a,b/shop?replicaSet=x",
		"-uri=mongodb://a,,b/?replicaSet=x", "-uri=mongodb://a:0,b/?replicaSet=x", "-uri=mongodb://a,b:99999/?replicaSet=x",
		"-uri=mongodb://a,localhost:37017/?replicaSet=x", "-uri=mongodb://a,shadow/?replicaSet=x",
		"-mirror-uri=mongodb://foo,B:27017", "-mirror-uri=mongodb://127.0.0.1:37017",
		"-expose=b:27017", "-expose=shadow:27017", "-expose=:37017", "-expose=0.0.0.0:37017", "-expose=proxy",
	} {
		_, err := parseConfig(append(args, opt), io.Discard)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("invalid config or credentials in error for %s: %v", opt, err)
		}
	}
}
