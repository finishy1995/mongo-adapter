package main

import (
	"bytes"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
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
	for _, args := range [][]string{nil, {"-uri="}, {"-uri"}, {"-unknown"}, {"-uri=x", "trailing"}, {"-uri=x", "-plugins=unknown"}} {
		if _, err := parseConfig(args, io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	var out bytes.Buffer
	if code := run([]string{"-h"}, &out); code != 0 {
		t.Fatalf("help exited with %d", code)
	}
	for _, name := range []string{"-listen", "-uri", "-expose", "-plugins", "-loglevel"} {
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
