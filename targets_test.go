package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/plugins"
)

func configFromYAML(t *testing.T, data string, args ...string) (config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "targets.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return parseConfig(append(args, "-config="+path), io.Discard)
}

const dualTargets = `targets:
  - mode: parse
    uri: mongodb://user:secret@shadow
    priority: 10
    read-percent: 40
  - mode: forward
    uri: mongodb://legacy
    priority: 20
    read-percent: 70
`

func TestTargetPlan(t *testing.T) {
	cfg, err := configFromYAML(t, dualTargets+"mirror-queue: 12\n", "-mirror-queue=17")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.primary != "legacy:27017" || cfg.mirror.Primary != cfg.primary || cfg.mirror.Capacity != 17 ||
		cfg.targets[0].Effective != 70 || cfg.targets[1].Effective != 30 || cfg.targets[1].ReadPercent != 40 ||
		cfg.mirror.TargetReadPercent != 30 || cfg.mirrorURI != cfg.targets[1].URI {
		t.Fatal("priority, clipping or flag override lost")
	}
	for _, tc := range []struct {
		requested, want []int
	}{
		{[]int{0}, []int{100}}, {[]int{0, 0, 0}, []int{100, 0, 0}},
		{[]int{70, 40, 15}, []int{70, 30, 0}}, {[]int{30, 40, 40}, []int{30, 40, 30}},
		{[]int{0, 75, 25}, []int{0, 75, 25}}, {[]int{20, 30, 10}, []int{60, 30, 10}},
	} {
		var targets []targetConfig
		for _, n := range tc.requested {
			targets = append(targets, targetConfig{ReadPercent: n})
		}
		allocateReads(targets)
		var got []int
		for _, target := range targets {
			got = append(got, target.Effective)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("requested %v got %v want %v", tc.requested, got, tc.want)
		}
	}
}

func TestTargetModes(t *testing.T) {
	cfg, err := configFromYAML(t, "targets: [{mode: parse, uri: 'mongodb://user:secret@db'}]")
	if err != nil || cfg.primary != "" || cfg.mirrorURI != "" || cfg.targets[0].Mode != modeParse || cfg.targets[0].Effective != 100 {
		t.Fatal("single parse", err)
	}
	cfg, err = configFromYAML(t, "targets: [{mode: forward, uri: 'mongodb://a,b/?replicaSet=old'}]\nlisten: ':37017'")
	if err != nil || cfg.setName != "old" || cfg.expose != "127.0.0.1:37017" || cfg.mirrorURI != "" {
		t.Fatal("single forward", err)
	}
	cfg, err = configFromYAML(t, `targets:
  - {mode: parse, uri: 'mongodb://b', priority: 1, read-percent: 40}
  - {mode: parse, uri: 'mongodb://user:secret@a', priority: 8, read-percent: 30}
  - {mode: parse, uri: 'mongodb://c', priority: 1, read-percent: 40}
`)
	if err != nil || cfg.primary != "" || cfg.mirror.Primary == "" || cfg.uri != "mongodb://user:secret@a" ||
		cfg.targets[1].URI != "mongodb://b" || cfg.targets[1].Effective != 40 || cfg.targets[2].Effective != 30 {
		t.Fatal("parsed primary, stable tie or multi-target share lost", err)
	}
	cfg, err = configFromYAML(t, strings.Replace(dualTargets, "mongodb://legacy", "mongodb://a,b/?replicaSet=old", 1)+
		"  - {mode: parse, uri: 'mongodb://other', priority: 5}\n")
	if err != nil || cfg.allowMember("other:27017") || cfg.allowMember("shadow:27017") || !cfg.allowMember("third:27017") {
		t.Fatal("replica set exclusions", err)
	}
	if _, err := configFromYAML(t, strings.Replace(dualTargets, "70", "100", 1), "-mirror-compare-reads"); err != nil {
		t.Fatal("comparison must use effective shares", err)
	}
}

func TestInvalidTargets(t *testing.T) {
	for i, file := range []string{
		"targets: []", "targets: null", "targets: secret", "targets: [secret]", "targets: [{}]",
		"targets: [{uri: 'mongodb://secret', mode: parse, mode: forward}]",
		"targets: [{uri: 'mongodb://secret', mode: forward, priority: 2.2}]",
		"targets: [{uri: 'mongodb://secret', mode: forward, read-percent: null}]",
		"targets: [{uri: 'mongodb://secret', mode: forward, percent: 70}]",
		"targets: [{uri: 'mongodb://secret', mode: unknown}]",
		"targets: [{uri: 'mongodb://user:secret@db', mode: forward}]",
		strings.Replace(dualTargets, "40", "-1", 1), strings.Replace(dualTargets, "40", "101", 1),
		strings.Replace(dualTargets, "40", "1.5", 1), strings.Replace(dualTargets, "20", "1", 1),
		strings.Replace(dualTargets, "parse", "forward", 1),
		dualTargets + "  - {mode: parse, uri: 'mongodb://SHADOW.:27017'}\n",
		dualTargets + "  - {mode: parse, uri: 'mongodb://legacy'}\n",
		dualTargets + "  - {mode: parse, uri: 'mongodb://127.0.0.1'}\n",
		strings.Replace(dualTargets, "forward", "parse", 1) + "  - {mode: parse, uri: 'mongodb://legacy'}\n",
		dualTargets + "read-split: '100:0'\n", dualTargets + "uri: mongodb://secret\n",
		dualTargets + "mirror-uri: mongodb://secret\n", dualTargets + "mirror-compare-reads: true\n",
	} {
		if _, err := configFromYAML(t, file); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("accepted invalid targets or leaked URI in case %d: %v", i, err)
		}
	}
	for _, flag := range []string{"-uri=", "-mirror-uri=mongodb://secret", "-read-split=50:50"} {
		if _, err := configFromYAML(t, dualTargets, flag); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("mixed old and new routes: %v", err)
		}
	}
}

func TestTargetStatus(t *testing.T) {
	cfg, err := configFromYAML(t, dualTargets+"  - {mode: parse, uri: 'mongodb://third'}\n")
	if err != nil {
		t.Fatal(err)
	}
	a := &statusAPI{metrics: &plugins.Metrics{}, targets: cfg.targets, mirrors: make([]mirrorMonitor, 2)}
	a.primaryOK.Store(true)
	for i := range a.mirrors {
		m := &a.mirrors[i]
		m.ok.Store(true)
		m.stats = func() mirror.Stats { return mirror.Stats{Sequence: uint64(i + 5), Gap: i == 1} }
		m.findings = func() []mirror.Finding { return []mirror.Finding{{Count: uint64(i + 1)}} }
	}
	h := getStatus(t, a, "/health", 503)
	if h["gap"] != true || h["target_ok"] != false || h["primary_ok"] != true {
		t.Fatal(h)
	}
	status := getStatus(t, a, "/status", 200)
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "mongodb://") {
		t.Fatal("status exposes target URI")
	}
	nodes := status["targets"].([]any)
	second := nodes[1].(map[string]any)
	if len(nodes) != 3 || nodes[0].(map[string]any)["primary"] != true || second["read_percent"] != 40.0 ||
		second["effective_read_percent"] != 30.0 || second["ok"] != true || second["mirror"].(map[string]any)["seq"] != 5.0 ||
		nodes[2].(map[string]any)["ok"] != false {
		t.Fatal(status)
	}
	raw, _ = json.Marshal(a.findings())
	if !strings.Contains(string(raw), `"count":2`) || strings.Index(string(raw), `"target":2`) >= strings.Index(string(raw), `"target":1`) {
		t.Fatal(string(raw))
	}
}

func TestDeploymentTemplate(t *testing.T) {
	template, err := os.ReadFile("deploy/adapter.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	file := strings.Replace(string(template), "REPLACE_WITH_ATLAS_SRV_URI", "mongodb://target80:27017/?directConnection=true", 1)
	cfg, err := configFromYAML(t, file)
	if err != nil || len(cfg.targets) != 2 || cfg.primary != "mongodb40:27017" || cfg.targets[0].Effective != 100 ||
		cfg.targets[1].Effective != 0 || cfg.mirror.Primary != cfg.primary || cfg.mirror.OplogDir != "/var/lib/mongo-adapter" {
		t.Fatal("deployment template no longer selects primary-only reads", err)
	}
}
