package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/plugins"
)

const defaultAdminFile = ".mongo-adapter/admin.token"

type config struct {
	uri, listen, expose, logLevel           string
	httpListen, pluginNames                 string
	writer, mirrorURI                       string
	authEnabled                             bool
	authFile, adminTokenFile                string
	args                                    []string
	switchDelay, relayIdleWake, readTimeout time.Duration
	metrics                                 *plugins.Metrics
	sourceConfig
	sources map[string]sourceConfig
	targets []targetConfig
}

func parseConfig(args []string, stderr io.Writer) (config, error) {
	var cfg config
	cfg.args = slices.Clone(args)
	flags := flag.NewFlagSet("mongo-adapter", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "YAML file with targets (name, mode, uri, username, password, priority, read-percent) and optional flag settings")
	flags.StringVar(&cfg.httpListen, "http-listen", "127.0.0.1:0", "private status and administration listener")
	flags.StringVar(&cfg.uri, "uri", "", "upstream MongoDB URI (required without YAML targets)")
	flags.StringVar(&cfg.listen, "listen", "0.0.0.0:27017", "local listen address")
	flags.StringVar(&cfg.expose, "expose", "127.0.0.1:27017", "address advertised to clients")
	flags.StringVar(&cfg.logLevel, "loglevel", "INFO", "DEBUG, INFO, WARN, ERROR")
	flags.StringVar(&cfg.mirrorURI, "mirror-uri", "", "legacy secondary read URI, never receives mirrored writes")
	split := flags.String("read-split", "100:0", "legacy read percentages, e.g. 30:70")
	flags.StringVar(&cfg.writer, "write-target", "", "writer name (default highest priority)")
	flags.BoolVar(&cfg.authEnabled, "auth-enabled", false, "require MongoDB SCRAM login on every application socket")
	flags.StringVar(&cfg.authFile, "auth-file", ".mongo-adapter/users.json", "private account file with sealed credentials")
	flags.StringVar(&cfg.adminTokenFile, "admin-token-file", defaultAdminFile, "private bearer token file for /reload and /auth/users")
	flags.DurationVar(&cfg.switchDelay, "switch-delay", 100*time.Millisecond, "write pause including drain, force switches at the deadline even with outstanding writes")
	flags.DurationVar(&cfg.readTimeout, "read-timeout", 10*time.Second, "timeout for driver-routed reads")
	flags.DurationVar(&cfg.relayIdleWake, "relay-idle-wake", 0, "local idle event loop wake interval (0 disables)")
	flags.StringVar(&cfg.pluginNames, "plugins", "", "comma-separated metrics: status,tps")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(stderr)
			flags.Usage()
		}
		return cfg, err
	}
	if flags.NArg() != 0 {
		return cfg, errors.New("unexpected positional arguments")
	}
	var err error
	if *path != "" {
		cfg.targets, err = applyFile(flags, *path)
		if err != nil {
			return cfg, err
		}
	}
	switch strings.ToUpper(cfg.logLevel) {
	case "DEBUG", "INFO", "WARN", "WARNING", "ERROR":
	default:
		return cfg, errors.New("invalid loglevel, use DEBUG, INFO, WARN or ERROR")
	}
	if cfg.relayIdleWake < 0 {
		return cfg, errors.New("-relay-idle-wake must be non-negative")
	}
	explicit := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if err := cfg.resolveTargets(explicit, *split); err != nil {
		return cfg, err
	}
	if cfg.switchDelay < 0 || cfg.switchDelay > time.Hour || cfg.readTimeout <= 0 {
		return cfg, errors.New("switch-delay must be 0..1h and read-timeout must be positive")
	}
	if strings.TrimSpace(cfg.httpListen) == "" || strings.TrimSpace(cfg.adminTokenFile) == "" {
		return cfg, errors.New("http-listen and admin-token-file must not be empty")
	}
	if cfg.authEnabled && strings.TrimSpace(cfg.authFile) == "" {
		return cfg, errors.New("-auth-file must name a private account file")
	}
	cfg.metrics, err = plugins.New(cfg.pluginNames)
	return cfg, err
}

func parseSplit(value string) (int, error) {
	parts := strings.Fields(value)
	if strings.Contains(value, ":") {
		parts = strings.Split(value, ":")
	}
	if len(parts) == 2 {
		legacy, a := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 8)
		target, b := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 8)
		if a == nil && b == nil && legacy+target == 100 {
			return int(target), nil
		}
	}
	return 0, errors.New("-read-split expects two non-negative legacy:target percentages totaling 100")
}

func serve(cfg config) error {
	log.SetLevelWithString(cfg.logLevel)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return serveRoutes(ctx, cfg)
}

func run(args []string, stderr io.Writer) int {
	cfg, err := parseConfig(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err == nil {
		err = serve(cfg)
	}
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}
