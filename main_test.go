package main

import (
	"bytes"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfig(t *testing.T) {
	const uri = "mongodb://127.0.0.1:28018"
	cfg, err := parseConfig([]string{"-uri", uri}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.uri != uri || cfg.listen != "0.0.0.0:27017" || cfg.expose != "127.0.0.1:27017" || cfg.logLevel != "INFO" || cfg.metrics != nil {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	cfg, err = parseConfig([]string{"-uri=" + uri, "-listen=127.0.0.1:0", "-expose=proxy:28019", "-loglevel=WARN", "-plugins=status,tps"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.listen != "127.0.0.1:0" || cfg.expose != "proxy:28019" || cfg.logLevel != "WARN" || cfg.metrics == nil {
		t.Fatalf("unexpected flags: %+v", cfg)
	}
}

func TestConfigErrorsAndHelp(t *testing.T) {
	for _, args := range [][]string{nil, {"-uri="}, {"-uri"}, {"-unknown"}, {"-uri=x", "trailing"}, {"-uri=x", "-plugins=unknown"}, {"-uri=x", "-relay-idle-wake=-1ms"}} {
		if _, err := parseConfig(args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	var out bytes.Buffer
	if code := run([]string{"-h"}, &out); code != 0 {
		t.Fatalf("help exited with %d", code)
	}
	for _, name := range []string{"-listen", "-uri", "-expose", "-plugins", "-loglevel", "-config", "-http-listen"} {
		if !strings.Contains(out.String(), name) {
			t.Errorf("help missing %s", name)
		}
	}
	out.Reset()
	if run([]string{"-unknown"}, &out) == 0 || strings.Count(out.String(), "-unknown") != 1 {
		t.Fatalf("expected one flag error, got %q", &out)
	}
}

func TestInvalidURIStopsStartup(t *testing.T) {
	var out bytes.Buffer
	code := run([]string{"-uri=invalid://example:secret@127.0.0.1", "-listen=127.0.0.1:0"}, &out)
	if code == 0 || !strings.Contains(out.String(), "-uri") || strings.Contains(out.String(), "secret") {
		t.Fatalf("expected redacted URI error, got %d: %s", code, &out)
	}
}

func TestListenErrorStopsStartup(t *testing.T) {
	// A private nonexistent socket lets the driver initialize without a live database.
	uri := "mongodb://" + url.PathEscape(filepath.Join(t.TempDir(), "missing.sock")) + "/"
	var out bytes.Buffer
	code := run([]string{"-uri=" + uri, "-listen=", "-plugins=status,tps"}, &out)
	if code == 0 || out.Len() == 0 || strings.Contains(out.String(), "check -uri") {
		t.Fatalf("expected listener error, got %d: %s", code, &out)
	}
}

func TestMirrorFlags(t *testing.T) {
	const uri = "mongodb://127.0.0.1:31017"
	const shadow = "mongodb://example:secret@127.0.0.1:32017"
	args := []string{"-uri=" + uri, "-mirror-uri=" + shadow, "-listen=127.0.0.1:0"}
	defaults, err := parseConfig(args, io.Discard)
	if err != nil || defaults.mirror.OplogDir != ".mongo-adapter" || defaults.mirror.Primary != defaults.primary || defaults.relayIdleWake != 0 ||
		defaults.mirror.FlushInterval != 10*time.Millisecond || defaults.mirror.FlushRecords != 64 || defaults.mirror.FlushBytes != 1<<20 {
		t.Fatalf("invalid oplog defaults: %v", err)
	}
	cfg, err := parseConfig(append(args, "-mirror-oplog=log-dir", "-mirror-lag=3s", "-mirror-timeout=5s", "-mirror-retries=0", "-mirror-queue=24", "-mirror-bytes=4096"), io.Discard)
	if err != nil || cfg.primary != "127.0.0.1:31017" || cfg.mirrorURI != shadow || cfg.mirror.Lag.String() != "3s" ||
		cfg.mirror.OplogDir != "log-dir" || cfg.mirror.Timeout.String() != "5s" || cfg.mirror.Retries != 0 || cfg.mirror.Capacity != 24 || cfg.mirror.MaxBytes != 4096 {
		t.Fatalf("incorrect mirror configuration: %v", err)
	}
	for _, arg := range []string{
		"-uri=mongodb://example:secret@host", "-uri=mongodb://host/?tls=true", "-uri=mongodb://a,b", "-uri=mongodb://host:65539",
		"-mirror-uri=mongodb://localhost:31017", "-mirror-uri=mongodb://host:30000,127.0.0.1:31017",
		"-mirror-uri=bad://example:secret@host", "-mirror-queue=0", "-mirror-bytes=-1", "-mirror-retries=-1",
		"-mirror-lag=-1s", "-mirror-timeout=0", "-mirror-oplog=", "-listen=:31017", "-listen=localhost:32017",
		"-mirror-flush-interval=0s", "-mirror-flush-records=-1", "-mirror-flush-bytes=0", "-relay-idle-wake=-1us",
	} {
		_, err := parseConfig(append(args, arg), io.Discard)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("accepted or leaked credentials for argument %q", arg)
		}
	}
	if src, err := parseSource("mongodb://source/?directConnection=true", "mongodb://shadow", "127.0.0.1:0"); err != nil || src.primary != "source:27017" {
		t.Fatalf("default port: %s %v", src.primary, err)
	}
}

func TestMountedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adapter.yaml")
	data := `uri: mongodb://mongodb40:27017
mirror-uri: 'mongodb+srv://test:S%23ecret@cluster.invalid/?retryWrites=true&w=majority'
http-listen: 127.0.0.1:8080
plugins: status,tps
mirror-queue: 38
mirror-bytes: 123456
mirror-flush-interval: 50ms
mirror-flush-records: 15
mirror-flush-bytes: 4567
relay-idle-wake: 250us
mirror-lag: 200ms
mirror-timeout: 3s
mirror-retries: 0
mirror-oplog: /var/lib/mongo-adapter
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig([]string{"-mirror-queue=24", "-config", path, "-mirror-timeout=6s", "-mirror-flush-records=12"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.primary != "mongodb40:27017" || cfg.httpListen != "127.0.0.1:8080" || cfg.metrics == nil ||
		cfg.mirror.Capacity != 24 || cfg.mirror.MaxBytes != 123456 || cfg.mirror.Lag != 200*time.Millisecond ||
		cfg.mirror.FlushInterval != 50*time.Millisecond || cfg.mirror.FlushRecords != 12 || cfg.mirror.FlushBytes != 4567 || cfg.relayIdleWake != 250*time.Microsecond ||
		cfg.mirror.Retries != 0 || cfg.mirror.Timeout != 6*time.Second || cfg.mirror.OplogDir != "/var/lib/mongo-adapter" ||
		cfg.mirrorURI != "mongodb+srv://test:S%23ecret@cluster.invalid/?retryWrites=true&w=majority" {
		t.Fatal("incorrect mounted settings or CLI precedence")
	}
	cfg, err = parseConfig([]string{"-config=" + path, "-mirror-uri=", "-plugins="}, io.Discard)
	if err != nil || cfg.metrics != nil || cfg.mirrorURI != "" || cfg.primary != "" {
		t.Fatal("explicit empty flag did not override the file")
	}
}

func TestMountedConfigFailures(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adapter.yaml")
	if _, err := parseConfig([]string{"-config=" + path}, io.Discard); err == nil {
		t.Fatal("missing file accepted")
	}
	for _, line := range []string{
		"uri: secret", "config: secret", "unknown: secret", "mirror-queue: secret",
		"mirror-uri: secret", "mirror-uri: [secret", "listen: {host: secret}", "---\nuri: secret",
	} {
		if err := os.WriteFile(path, []byte("uri: mongodb://source\n"+line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := parseConfig([]string{"-config", path}, io.Discard)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("accepted invalid config or exposed a value for %q: %v", line, err)
		}
	}
}
