package mirror

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadSchedule(t *testing.T) {
	for _, weights := range [][]int{{30}, {33, 33, 34}, {0, 7, 3, 23}, {1, 98, 1}, {0, 0}} {
		var targets []*Verifier
		for _, n := range weights {
			targets = append(targets, &Verifier{cfg: Config{TargetReadPercent: n}})
		}
		router, err := NewRouter(targets...)
		if err != nil {
			t.Fatal(err)
		}
		counts := make(map[*Verifier]int)
		for _, v := range router.slots {
			counts[v]++
		}
		for i, v := range targets {
			if counts[v] != weights[i] {
				t.Fatalf("weights %v target %d got %d", weights, i, counts[v])
			}
		}
		if router.SplitReads() != (counts[nil] < 100) {
			t.Fatal("wrong split state")
		}
	}
	v := &Verifier{cfg: Config{TargetReadPercent: 51}}
	if _, err := NewRouter(v, v); err == nil {
		t.Fatal("accepted an overallocated schedule")
	}
}

func TestJournalConfigs(t *testing.T) {
	cfg := testConfig()
	cfg.Primary, cfg.OplogDir = "primary", t.TempDir()
	a := Destination{URI: "mongodb://a"}
	b := Destination{URI: "mongodb://b"}
	one, err := journalConfigs(cfg, []Destination{b})
	if err != nil || one[0] != cfg {
		t.Fatal("legacy journal identity changed", err)
	}
	many, err := journalConfigs(cfg, []Destination{b, a})
	if err != nil || many[0].OplogDir == many[1].OplogDir || many[1].OplogDir != cfg.OplogDir ||
		many[0].Primary != many[1].Primary || many[0].Primary == cfg.Primary || many[0].logLabel == many[1].logLabel {
		t.Fatal("expected distinct directories with a common deployment identity", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.OplogDir, "oplog.db"), []byte("placeholder"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := journalConfigs(cfg, []Destination{a, b}); err == nil {
		t.Fatal("missing journal silently started a new verification window")
	}
}
