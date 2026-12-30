package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"finishy1995/mongo-adapter/library/log"
	"finishy1995/mongo-adapter/network"
	"finishy1995/mongo-adapter/plugins"
	"finishy1995/mongo-adapter/protocol"
)

type config struct {
	uri, listen, expose, logLevel string
	metrics                       *plugins.Metrics
}

func parseConfig(args []string, stderr io.Writer) (config, error) {
	var cfg config
	flags := flag.NewFlagSet("mongo-adapter", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.uri, "uri", "", "upstream MongoDB URI (required)")
	flags.StringVar(&cfg.listen, "listen", "0.0.0.0:27017", "local listen address")
	flags.StringVar(&cfg.expose, "expose", "127.0.0.1:27017", "address advertised to clients")
	flags.StringVar(&cfg.logLevel, "loglevel", "INFO", "DEBUG, INFO, WARN, ERROR")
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
	if cfg.uri == "" {
		return cfg, errors.New("-uri parameter is required")
	}
	var err error
	cfg.metrics, err = plugins.New(*names)
	return cfg, err
}

func serve(cfg config) error {
	log.SetLevelWithString(cfg.logLevel)
	if err := protocol.RegisterMongoDBByURI(cfg.uri); err != nil {
		// Driver parse errors may include credentials from the URI.
		return errors.New("cannot initialize MongoDB client, check -uri")
	}
	defer protocol.DisconnectMongoDB(context.Background())
	protocol.RegisterExposeAddress(cfg.expose)
	var hooks []protocol.Hook
	if cfg.metrics != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go cfg.metrics.Run(ctx)
		hooks = append(hooks, cfg.metrics.Observe)
	}
	return network.ListenAndServe(cfg.listen, protocol.NewServer(hooks...))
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
