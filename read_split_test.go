package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/plugins"
)

func TestReadSplitConfig(t *testing.T) {
	args := []string{"-uri=mongodb://legacy", "-mirror-uri=mongodb://target"}
	cfg, err := parseConfig(args, io.Discard)
	if err != nil || cfg.mirror.TargetReadPercent != 0 || cfg.mirror.CompareReads {
		t.Fatal(err)
	}
	for val, want := range map[string]int{"50:50": 50, "0:100": 100, "30 70": 70, "100:0": 0} {
		cfg, err = parseConfig(append(args, "-read-split="+val), io.Discard)
		if err != nil || cfg.mirror.TargetReadPercent != want {
			t.Fatal(val, err)
		}
	}
	for _, val := range []string{"", "1:2", "1.5:98.5", "-1:101", "50", "50:50:0", "50::50", "20 100"} {
		if _, err = parseConfig(append(args, "-read-split="+val), io.Discard); err == nil {
			t.Fatal(val)
		}
	}
	if _, err = parseConfig([]string{args[0], "-read-split=0:100"}, io.Discard); err == nil {
		t.Fatal("no target")
	}
	if _, err = parseConfig(append(args, "-read-split=50:50", "-mirror-compare-reads"), io.Discard); err == nil {
		t.Fatal("double read")
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("uri: mongodb://legacy\nmirror-uri: mongodb://target\nread-split: '30:70'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = parseConfig([]string{"-config=" + path}, io.Discard)
	if err != nil || cfg.mirror.TargetReadPercent != 70 {
		t.Fatal(err)
	}
	cfg, err = parseConfig([]string{"-read-split=100:0", "-config=" + path, "-mirror-compare-reads"}, io.Discard)
	if err != nil || cfg.mirror.TargetReadPercent != 0 || !cfg.mirror.CompareReads {
		t.Fatal(err)
	}
}

func TestCompatibilityHTTP(t *testing.T) {
	a := statusAPI{metrics: &plugins.Metrics{}}
	req := httptest.NewRequest(http.MethodGet, "/compatibility", nil)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
	a.targets = []targetConfig{{Mode: modeForward}, {Mode: modeParse}}
	a.mirrors = []mirrorMonitor{{stats: func() mirror.Stats { return mirror.Stats{} },
		findings: func() []mirror.Finding { return []mirror.Finding{{Rule: "projection_path_collision", Count: 3}} }}}
	w = httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(`"count":3`)) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w)
	}
}
