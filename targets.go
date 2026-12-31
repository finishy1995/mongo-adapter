package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"finishy1995/mongo-adapter/routing"

	"gopkg.in/yaml.v3"
)

const (
	modeForward = "forward"
	modeParse   = "parse"
)

type targetConfig = routing.Route

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Allocate percentage points in priority order. Ties retain file order.
// Unclaimed reads stay with the primary, including when all shares are omitted.
func allocateReads(targets []targetConfig, writer string) {
	slices.SortStableFunc(targets, func(a, b targetConfig) int {
		return cmp.Compare(b.Priority, a.Priority)
	})
	remaining, owner := 100, 0
	for i := range targets {
		t := &targets[i]
		if writer != "" && t.Name == writer {
			owner = i
		}
		t.Effective = min(t.ReadPercent, remaining)
		remaining -= t.Effective
	}
	targets[owner].Effective += remaining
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
			case "name":
				if !validName.MatchString(value.Value) {
					return nil, fmt.Errorf("targets[%d]: invalid name", i)
				}
				t.Name = value.Value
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
				return nil, fmt.Errorf("targets[%d]: unknown setting, use name, uri, mode, priority or read-percent", i)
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
// A raw connection carries the application's authentication. Parsed targets
// have separate driver pools with their own configured identities.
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
	if len(cfg.targets) > 256 {
		return errors.New("at most 256 targets are supported")
	}
	names := map[string]bool{}
	for i := range cfg.targets {
		t := &cfg.targets[i]
		if t.Name == "" {
			t.Name = fmt.Sprintf("target-%d", i+1)
		}
		if names[t.Name] {
			return errors.New("duplicate target name")
		}
		names[t.Name] = true
	}
	allocateReads(cfg.targets, cfg.writer)
	first := cfg.targets[0]
	if cfg.writer == "" {
		cfg.writer = first.Name
	}
	if !names[cfg.writer] {
		return errors.New("write-target must identify a configured target")
	}
	cfg.uri = first.URI
	cfg.sources = make(map[string]sourceConfig)
	cfg.listener = cfg.listen
	if !explicit["expose"] && (cfg.tokenFile != "" || cfg.authEnabled) {
		cfg.expose = defaultExposure(cfg.listen)
	}
	for _, t := range cfg.targets {
		if t.Mode != modeForward {
			continue
		}
		if len(cfg.sources) > 0 {
			return errors.New("only one forward target is allowed")
		}
		if t.Name != cfg.writer && cfg.tokenFile == "" {
			return errors.New("a non-writer forward target requires a trusted reloadable listener")
		}
		src, err := parseSource(t.URI, "", cfg.listen)
		if err != nil {
			return err
		}
		for _, other := range cfg.targets {
			if other.Name != t.Name {
				if err := src.excludeTarget(other.URI); err != nil {
					return err
				}
			}
		}
		if src.setName != "" {
			if !explicit["expose"] {
				cfg.expose = defaultExposure(cfg.listen)
			}
			if err := src.setExposure(cfg.expose); err != nil {
				return err
			}
		}
		cfg.sources[t.Name] = src
		if t.Name == cfg.writer {
			cfg.sourceConfig = src
		}
	}
	if len(cfg.sources) == 0 && (len(cfg.targets) > 1 || !explicit["uri"]) {
		for _, t := range cfg.targets {
			if err := cfg.excludeTarget(t.URI); err != nil {
				return err
			}
		}
	}
	return nil
}

func (cfg config) selection() routing.Selection {
	return routing.Selection{Writer: cfg.writer, Routes: cfg.targets, Delay: cfg.switchDelay}
}
