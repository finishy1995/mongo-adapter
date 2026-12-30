package main

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	modeForward = "forward"
	modeParse   = "parse"
)

// URI stays private even when the resolved routing plan is shown in /status.
type targetConfig struct {
	URI         string `json:"-"`
	Mode        string `json:"mode"`
	Priority    int    `json:"priority"`
	ReadPercent int    `json:"read_percent"`
	Effective   int    `json:"effective_read_percent"`
}

// Allocate percentage points in priority order. Ties retain file order.
// Unclaimed reads stay with the primary, including when all shares are omitted.
func allocateReads(targets []targetConfig) {
	slices.SortStableFunc(targets, func(a, b targetConfig) int {
		return cmp.Compare(b.Priority, a.Priority)
	})
	remaining := 100
	for i := range targets {
		t := &targets[i]
		t.Effective = min(t.ReadPercent, remaining)
		remaining -= t.Effective
	}
	targets[0].Effective += remaining
}

func parseTargets(node yaml.Node) ([]targetConfig, error) {
	var rows []map[string]yaml.Node
	if node.Kind != yaml.SequenceNode || node.Decode(&rows) != nil || len(rows) == 0 {
		return nil, errors.New("invalid -config: targets must be a non-empty list of mappings with unique keys")
	}
	targets := make([]targetConfig, len(rows))
	for i, row := range rows {
		t := &targets[i]
		for name, value := range row {
			if value.Kind != yaml.ScalarNode || value.ShortTag() == "!!null" {
				return nil, fmt.Errorf("targets[%d]: expected scalar settings", i)
			}
			switch name {
			case "uri":
				t.URI = value.Value
			case "mode":
				t.Mode = value.Value
			case "priority":
				n, err := strconv.Atoi(value.Value)
				if err != nil {
					return nil, fmt.Errorf("targets[%d]: priority must be an integer", i)
				}
				t.Priority = n
			case "read-percent":
				n, err := strconv.Atoi(value.Value)
				if err != nil || n < 0 || n > 100 {
					return nil, fmt.Errorf("targets[%d]: read-percent must be an integer from 0 to 100", i)
				}
				t.ReadPercent = n
			default:
				return nil, fmt.Errorf("targets[%d]: unknown setting, use uri, mode, priority or read-percent", i)
			}
		}
		if strings.TrimSpace(t.URI) == "" || (t.Mode != modeForward && t.Mode != modeParse) {
			return nil, fmt.Errorf("targets[%d]: uri and mode (forward or parse) are required", i)
		}
	}
	return targets, nil
}

// Apply only file defaults so flags win regardless of their position. YAML
// and flag conversion errors can contain secrets, including whole URI lines.
func applyFile(flags *flag.FlagSet, path string) ([]targetConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open -config: %w", err)
	}
	defer f.Close()
	var values map[string]yaml.Node
	decoder := yaml.NewDecoder(f)
	if decoder.Decode(&values) != nil || values == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid -config: expected one YAML mapping with unique settings")
	}
	if _, nested := values["config"]; nested {
		return nil, errors.New("nested -config is not supported")
	}
	var targets []targetConfig
	if node, ok := values["targets"]; ok {
		targets, err = parseTargets(node)
		if err != nil {
			return nil, err
		}
		delete(values, "targets")
	}
	flags.Visit(func(f *flag.Flag) { delete(values, f.Name) })
	for name, value := range values {
		if flags.Lookup(name) == nil {
			return nil, errors.New("unknown setting in -config, see -help for supported flags")
		}
		if value.Kind != yaml.ScalarNode || value.ShortTag() == "!!null" || flags.Set(name, value.Value) != nil {
			return nil, fmt.Errorf("invalid -%s value in -config", name)
		}
	}
	return targets, nil
}

// Normalize both configuration formats before selecting the serving path.
// A raw socket carries one client's authentication. Only the primary can own it.
func (cfg *config) resolveTargets(explicit map[string]bool, split string) error {
	if cfg.targets == nil {
		if cfg.uri == "" {
			return errors.New("-uri or YAML targets is required")
		}
		percent, err := parseSplit(split)
		if err != nil {
			return err
		}
		cfg.targets = []targetConfig{{URI: cfg.uri, Mode: modeParse, Priority: 1, ReadPercent: 100 - percent}}
		if cfg.mirrorURI != "" {
			cfg.targets[0].Mode = modeForward
			cfg.targets = append(cfg.targets, targetConfig{URI: cfg.mirrorURI, Mode: modeParse, ReadPercent: percent})
		} else if percent > 0 {
			return errors.New("read splitting requires -mirror-uri")
		}
	} else if explicit["uri"] || explicit["mirror-uri"] || explicit["read-split"] {
		return errors.New("YAML targets cannot be combined with uri, mirror-uri or read-split")
	}
	allocateReads(cfg.targets)
	first := cfg.targets[0]
	cfg.uri = first.URI
	if len(cfg.targets) > 1 {
		cfg.mirrorURI = cfg.targets[1].URI
		cfg.mirror.TargetReadPercent = cfg.targets[1].Effective
	}
	if cfg.mirror.CompareReads && (len(cfg.targets) == 1 || first.Effective != 100) {
		return errors.New("-mirror-compare-reads requires mirrors and 100% primary reads")
	}
	for _, t := range cfg.targets[1:] {
		if t.Mode != modeParse {
			return errors.New("only the highest-priority target can use forward mode, all sync targets must use parse")
		}
	}
	if first.Mode == modeForward {
		var err error
		cfg.sourceConfig, err = parseSource(first.URI, "", cfg.listen)
		if err != nil {
			return err
		}
		for _, t := range cfg.targets[1:] {
			if err := cfg.excludeTarget(t.URI); err != nil {
				return err
			}
		}
		if cfg.setName != "" {
			if !explicit["expose"] {
				cfg.expose = defaultExposure(cfg.listen)
			}
			if err := cfg.setExposure(cfg.expose); err != nil {
				return err
			}
		}
		cfg.mirror.Primary = cfg.primary
	} else if len(cfg.targets) > 1 || !explicit["uri"] {
		cfg.listener = cfg.listen
		for _, t := range cfg.targets {
			if err := cfg.excludeTarget(t.URI); err != nil {
				return err
			}
		}
		cfg.mirror.Primary = fmt.Sprintf("parse:%x", sha256.Sum256([]byte(first.URI)))
	}
	return nil
}
