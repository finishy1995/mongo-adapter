package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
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

	"gopkg.in/yaml.v3"
)

type config struct {
	uri, listen, expose, logLevel string
	httpListen                    string
	metrics                       *plugins.Metrics
	primary, mirrorURI            string
	mirror                        mirror.Config
}

func parseConfig(args []string, stderr io.Writer) (config, error) {
	var cfg config
	flags := flag.NewFlagSet("mongo-adapter", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "YAML file with flag names as keys (explicit flags override the file)")
	flags.StringVar(&cfg.httpListen, "http-listen", "", "private HTTP address for GET /health and /status (off by default)")
	flags.StringVar(&cfg.uri, "uri", "", "upstream MongoDB URI (required)")
	flags.StringVar(&cfg.listen, "listen", "0.0.0.0:27017", "local listen address")
	flags.StringVar(&cfg.expose, "expose", "127.0.0.1:27017", "address advertised to clients")
	flags.StringVar(&cfg.logLevel, "loglevel", "INFO", "DEBUG, INFO, WARN, ERROR")
	flags.StringVar(&cfg.mirrorURI, "mirror-uri", "", "independent validation MongoDB URI (enables raw primary relay)")
	flags.StringVar(&cfg.mirror.OplogDir, "mirror-oplog", ".mongo-adapter", "durable oplog directory for this primary and target")
	flags.IntVar(&cfg.mirror.Capacity, "mirror-queue", 4096, "maximum outstanding mirror operations")
	flags.Int64Var(&cfg.mirror.MaxBytes, "mirror-bytes", 128<<20, "maximum retained mirror frame bytes")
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
	if *path != "" {
		if err := applyFile(flags, *path); err != nil {
			return cfg, err
		}
	}
	if cfg.uri == "" {
		return cfg, errors.New("-uri parameter is required")
	}
	var err error
	if cfg.mirrorURI != "" {
		cfg.primary, err = primaryAddress(cfg.uri, cfg.mirrorURI, cfg.listen)
		if err != nil {
			return cfg, err
		}
		cfg.mirror.Primary = cfg.primary
		if cfg.mirror.OplogDir == "" || cfg.mirror.Capacity < 1 || cfg.mirror.Capacity > 1000000 || cfg.mirror.MaxBytes < 1 ||
			cfg.mirror.Lag < 0 || cfg.mirror.Lag > 24*time.Hour || cfg.mirror.Timeout <= 0 ||
			cfg.mirror.Retries < 0 || cfg.mirror.Retries > 20 {
			return cfg, errors.New("invalid mirror limits, lag, timeout or retries")
		}
	}
	cfg.metrics, err = plugins.New(*names)
	return cfg, err
}

// Apply only file defaults so flags win regardless of their position. YAML
// and flag conversion errors can contain secrets, including whole URI lines.
func applyFile(flags *flag.FlagSet, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open -config: %w", err)
	}
	defer f.Close()
	var values map[string]string
	decoder := yaml.NewDecoder(f)
	if decoder.Decode(&values) != nil || values == nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid -config: expected one YAML mapping with unique scalar settings")
	}
	if _, nested := values["config"]; nested {
		return errors.New("nested -config is not supported")
	}
	flags.Visit(func(f *flag.Flag) { delete(values, f.Name) })
	for name, value := range values {
		if flags.Lookup(name) == nil {
			return errors.New("unknown setting in -config, see -help for supported flags")
		}
		if err := flags.Set(name, value); err != nil {
			return fmt.Errorf("invalid -%s value in -config", name)
		}
	}
	return nil
}

// A transparent connection has no SDK on the primary side. Reject credentials
// and options here instead of silently ignoring a TLS or topology setting.
func primaryAddress(uri, target, listen string) (string, error) {
	src, err := url.Parse(uri)
	if err != nil || src.Scheme != "mongodb" || src.Hostname() == "" || strings.Contains(src.Host, ",") ||
		src.User != nil || (src.Path != "" && src.Path != "/") || src.Fragment != "" ||
		(src.RawQuery != "" && src.RawQuery != "directConnection=true") {
		return "", errors.New("mirror mode requires -uri=mongodb://host:port with one plain TCP endpoint, clients authenticate directly")
	}
	port := src.Port()
	if port == "" {
		port = "27017"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n <= 0 || n > 65535 {
		return "", errors.New("invalid primary port")
	}
	listenerHost, listenerPort, err := net.SplitHostPort(listen)
	if err != nil {
		return "", errors.New("invalid -listen address")
	}
	conflict := func(host, p string) bool {
		wildcard := listenerHost == "" || net.ParseIP(listenerHost).IsUnspecified()
		return listenerPort == p && (sameHost(listenerHost, host) || wildcard && isLoopback(host))
	}
	if conflict(src.Hostname(), port) {
		return "", errors.New("primary must not point at the adapter listener")
	}
	dst, err := url.Parse(target)
	if err != nil || dst.Hostname() == "" || (dst.Scheme != "mongodb" && dst.Scheme != "mongodb+srv") {
		return "", errors.New("invalid -mirror-uri")
	}
	for _, host := range strings.Split(dst.Host, ",") {
		u := url.URL{Host: host}
		p := u.Port()
		if p == "" {
			p = "27017"
		}
		if conflict(u.Hostname(), p) || p == port && sameHost(src.Hostname(), u.Hostname()) {
			return "", errors.New("primary and mirror must be separate deployments")
		}
	}
	return net.JoinHostPort(src.Hostname(), port), nil
}

func sameHost(a, b string) bool {
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, ".")) ||
		(isLoopback(a) && isLoopback(b)) || net.ParseIP(a) != nil && net.ParseIP(a).Equal(net.ParseIP(b))
}

func isLoopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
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
	var v *mirror.Verifier
	if cfg.mirrorURI != "" {
		var err error
		v, err = mirror.Connect(cfg.mirrorURI, cfg.mirror)
		if err != nil {
			return err
		}
		defer v.Close()
	} else {
		if err := protocol.RegisterMongoDBByURI(cfg.uri); err != nil {
			// Driver parse errors may include credentials from the URI.
			return errors.New("cannot initialize MongoDB client, check -uri")
		}
		defer protocol.DisconnectMongoDB(context.Background())
		previous := protocol.RegisterExposeAddress(cfg.expose)
		defer protocol.RegisterExposeAddress(previous)
	}
	ready := make(chan struct{})
	if cfg.httpListen != "" {
		stop, err := startHTTP(ctx, cfg, v, ready)
		if err != nil {
			return err
		}
		defer stop()
	}
	onBoot := func() { close(ready) }
	if v != nil {
		relay := network.Relay{Primary: cfg.primary, Mirror: v, Hook: hook}
		err := relay.ListenAndServeContext(ctx, cfg.listen, onBoot)
		// After ingress stops, let outstanding target writes finish before
		// cancellation would fence an ambiguous write on normal container stop.
		if ctx.Err() != nil {
			deadline := time.Now().Add(20 * time.Second)
			for s := v.Stats(); !s.Gap && s.Pending > 0 && time.Now().Before(deadline); s = v.Stats() {
				time.Sleep(50 * time.Millisecond)
			}
		}
		return err
	}
	var hooks []protocol.Hook
	if hook != nil {
		hooks = append(hooks, hook)
	}
	return network.ListenAndServeContext(ctx, cfg.listen, protocol.NewServer(hooks...), onBoot)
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
