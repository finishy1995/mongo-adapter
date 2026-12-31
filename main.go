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
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/protocol"
)

type config struct {
	uri, listen, expose, logLevel           string
	httpListen, tokenFile, pluginNames      string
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
	path := flags.String("config", "", "YAML file with targets (name, mode, uri, priority, read-percent) and optional flag settings")
	flags.StringVar(&cfg.httpListen, "http-listen", "", "private status and administration listener")
	flags.StringVar(&cfg.uri, "uri", "", "upstream MongoDB URI (required without YAML targets)")
	flags.StringVar(&cfg.listen, "listen", "0.0.0.0:27017", "local listen address")
	flags.StringVar(&cfg.expose, "expose", "127.0.0.1:27017", "address advertised to clients")
	flags.StringVar(&cfg.logLevel, "loglevel", "INFO", "DEBUG, INFO, WARN, ERROR")
	flags.StringVar(&cfg.mirrorURI, "mirror-uri", "", "legacy secondary read URI, never receives mirrored writes")
	split := flags.String("read-split", "100:0", "legacy read percentages, e.g. 30:70")
	flags.StringVar(&cfg.writer, "write-target", "", "writer name (default highest priority)")
	flags.StringVar(&cfg.tokenFile, "reload-token-file", "", "bearer token file to enable POST /reload on a trusted listener")
	flags.BoolVar(&cfg.authEnabled, "auth-enabled", false, "require MongoDB SCRAM login on every application socket")
	flags.StringVar(&cfg.authFile, "auth-file", ".mongo-adapter/users.json", "private application SCRAM verifier file")
	flags.StringVar(&cfg.adminTokenFile, "admin-token-file", "", "private bearer token file for /auth/users")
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
	if cfg.tokenFile != "" && (*path == "" || cfg.httpListen == "" || len(cfg.targets) < 2) {
		return cfg, errors.New("-reload-token-file requires -config, -http-listen and multiple targets")
	}
	if cfg.adminTokenFile != "" && (!cfg.authEnabled || cfg.httpListen == "") {
		return cfg, errors.New("-admin-token-file requires -auth-enabled and -http-listen")
	}
	if cfg.authEnabled && strings.TrimSpace(cfg.authFile) == "" {
		return cfg, errors.New("-auth-file must name a private SCRAM verifier file")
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
	if cfg.httpListen != "" && cfg.metrics == nil {
		cfg.metrics = &plugins.Metrics{}
	}
	var hook protocol.Hook
	if cfg.metrics != nil {
		go cfg.metrics.Run(ctx)
		hook = cfg.metrics.Observe
	}
	if len(cfg.targets) > 1 || cfg.authEnabled {
		return serveRoutes(ctx, cfg, hook)
	}
	var rs *network.ReplicaSet
	var err error
	if cfg.setName != "" {
		rs, err = network.MonitorReplicaSet(ctx, cfg.seeds, cfg.setName, cfg.allowMember)
		if err != nil {
			return err
		}
		defer rs.Close()
	}
	if cfg.targets[0].Mode == modeParse {
		if err := protocol.RegisterMongoDBByURI(cfg.uri); err != nil {
			// Driver parse errors may include credentials from the URI.
			return errors.New("cannot initialize MongoDB client, check primary uri or -uri")
		}
		defer protocol.DisconnectMongoDB(context.Background())
		previous := protocol.RegisterExposeAddress(cfg.expose)
		defer protocol.RegisterExposeAddress(previous)
	}
	ready := make(chan struct{})
	if cfg.httpListen != "" {
		stop, err := startHTTP(ctx, cfg, nil, rs, ready)
		if err != nil {
			return err
		}
		defer stop()
	}
	onBoot := func() { close(ready) }
	if cfg.targets[0].Mode == modeForward {
		relay := network.Relay{Primary: cfg.primary, ReplicaSet: rs, Expose: cfg.expose, Hook: hook, IdleWake: cfg.relayIdleWake}
		return relay.ListenAndServeContext(ctx, cfg.listen, onBoot)
	}
	var hooks []protocol.Hook
	if hook != nil {
		hooks = append(hooks, hook)
	}
	target := network.Server{IdleWake: cfg.relayIdleWake}
	return target.Serve(ctx, cfg.listen, protocol.NewServer(hooks...), onBoot)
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
