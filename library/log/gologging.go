package log

import (
	"os"
	"sync"

	"github.com/op/go-logging"
)

type goLoggingLogger struct {
	// go-logging stores per-module levels in an unsynchronized map.
	mu  sync.RWMutex
	log *logging.Logger
}

const (
	ModuleName = "MongoAdapter"
)

var (
	levelMap = map[Level]logging.Level{
		DEBUG:   logging.DEBUG,
		INFO:    logging.INFO,
		WARNING: logging.WARNING,
		ERROR:   logging.ERROR,
	}
)

func newGoLoggingLogger() *goLoggingLogger {
	format := logging.MustStringFormatter(
		`%{color}%{time:15:04:05.000} [%{level:.4s}] ▶ %{color:reset} %{message}`,
	)
	backend := logging.NewBackendFormatter(logging.NewLogBackend(os.Stdout, "", 0), format)
	log := &goLoggingLogger{
		log: logging.MustGetLogger(ModuleName),
	}
	logging.SetBackend(backend)

	return log
}

func (g *goLoggingLogger) Debugf(s string, i ...interface{}) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	g.log.Debugf(s, i...)
}

func (g *goLoggingLogger) Infof(s string, i ...interface{}) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	g.log.Infof(s, i...)
}

func (g *goLoggingLogger) Warnf(s string, i ...interface{}) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	g.log.Warningf(s, i...)
}

func (g *goLoggingLogger) Errorf(s string, i ...interface{}) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	g.log.Errorf(s, i...)
}

func (g *goLoggingLogger) Fatalf(s string, i ...interface{}) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	g.log.Fatalf(s, i...)
}

func (g *goLoggingLogger) SetLevel(level Level) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if l, ok := levelMap[level]; ok {
		logging.SetLevel(l, ModuleName)
	} else {
		logging.SetLevel(levelMap[DefaultLevel], ModuleName)
	}
}
