package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/mirror"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/protocol"
)

type config struct {
	uri, listen, expose, logLevel string
	httpListen                    string
	relayIdleWake                 time.Duration
	metrics                       *plugins.Metrics
	mirrorURI                     string
	sourceConfig
	targets []targetConfig
	mirror  mirror.Config
}

func parseConfig(args []string, stderr io.Writer) (config, error) {
	var cfg config
	flags := flag.NewFlagSet("mongo-adapter", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "YAML file with targets (mode, uri, priority, read-percent) and optional flag settings")
	flags.StringVar(&cfg.httpListen, "http-listen", "", "private HTTP address for GET /health and /status (off by default)")
	flags.StringVar(&cfg.uri, "uri", "", "upstream MongoDB URI (required without YAML targets)")
	flags.StringVar(&cfg.listen, "listen", "0.0.0.0:27017", "local listen address")
	flags.StringVar(&cfg.expose, "expose", "127.0.0.1:27017", "address advertised to clients")
	flags.StringVar(&cfg.logLevel, "loglevel", "INFO", "DEBUG, INFO, WARN, ERROR")
	flags.StringVar(&cfg.mirrorURI, "mirror-uri", "", "independent target MongoDB URI (enables raw primary relay)")
	split := flags.String("read-split", "100:0", "legacy:target read percentages, e.g. 30:70 (target reads share the mirror identity, trusted clients only)")
	flags.BoolVar(&cfg.mirror.CompareReads, "mirror-compare-reads", false, "also replay legacy reads for result comparison (requires 100:0)")
	flags.DurationVar(&cfg.relayIdleWake, "relay-idle-wake", 0, "local idle event loop wake interval in either mode (0 disables, consumes extra CPU)")
	flags.StringVar(&cfg.mirror.OplogDir, "mirror-oplog", ".mongo-adapter", "durable oplog directory for this primary and target")
	flags.IntVar(&cfg.mirror.Capacity, "mirror-queue", 4096, "maximum outstanding mirror operations")
	flags.Int64Var(&cfg.mirror.MaxBytes, "mirror-bytes", 128<<20, "maximum retained mirror frame bytes")
	flags.DurationVar(&cfg.mirror.FlushInterval, "mirror-flush-interval", mirror.DefaultFlushInterval, "maximum collection time for one asynchronous journal batch")
	flags.IntVar(&cfg.mirror.FlushRecords, "mirror-flush-records", mirror.DefaultFlushRecords, "flush the journal after this many request or reply records")
	flags.Int64Var(&cfg.mirror.FlushBytes, "mirror-flush-bytes", mirror.DefaultFlushBytes, "flush the journal when buffered record bytes reach this threshold")
	flags.DurationVar(&cfg.mirror.Timeout, "mirror-timeout", 10*time.Second, "target timeout per attempt")
	flags.DurationVar(&cfg.mirror.Lag, "mirror-lag", 0, "minimum sync lag before adding 1s for a read recheck")
	flags.IntVar(&cfg.mirror.Retries, "mirror-retries", 2, "extra attempts for reads and writes not yet sent")
	names := flags.String("plugins", "", "comma-separated metrics: status,tps")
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
	if len(cfg.targets) > 1 {
		if cfg.mirror.FlushInterval <= 0 || cfg.mirror.FlushRecords <= 0 || cfg.mirror.FlushBytes <= 0 {
			return cfg, errors.New("mirror flush interval, record and byte thresholds must be positive")
		}
		if cfg.mirror.OplogDir == "" || cfg.mirror.Capacity < 1 || cfg.mirror.Capacity > 1000000 || cfg.mirror.MaxBytes < 1 ||
			cfg.mirror.Lag < 0 || cfg.mirror.Lag > 24*time.Hour || cfg.mirror.Timeout <= 0 ||
			cfg.mirror.Retries < 0 || cfg.mirror.Retries > 20 {
			return cfg, errors.New("invalid mirror limits, lag, timeout or retries")
		}
	}
	cfg.metrics, err = plugins.New(*names)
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
	var destinations []mirror.Destination
	for _, target := range cfg.targets[1:] {
		destinations = append(destinations, mirror.Destination{URI: target.URI, ReadPercent: target.Effective})
	}
	router, err := mirror.ConnectTargets(cfg.mirror, destinations)
	if err != nil {
		return err
	}
	defer func() {
		// Let admitted writes finish on normal shutdown before cancellation
		// could fence an ambiguous mutation on any of the targets.
		var grace time.Duration
		if ctx.Err() != nil {
			grace = 20 * time.Second
		}
		router.Close(grace)
	}()
	ready := make(chan struct{})
	if cfg.httpListen != "" {
		stop, err := startHTTP(ctx, cfg, router, rs, ready)
		if err != nil {
			return err
		}
		defer stop()
	}
	onBoot := func() { close(ready) }
	if cfg.targets[0].Mode == modeForward {
		relay := network.Relay{Primary: cfg.primary, ReplicaSet: rs, Expose: cfg.expose, Mirrors: router, Hook: hook, IdleWake: cfg.relayIdleWake}
		return relay.ListenAndServeContext(ctx, cfg.listen, onBoot)
	}
	var hooks []protocol.Hook
	if hook != nil {
		hooks = append(hooks, hook)
	}
	target := network.Server{IdleWake: cfg.relayIdleWake, Mirrors: router}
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
