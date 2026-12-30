package log

import (
	"bytes"
	"strings"
	"testing"

	"github.com/op/go-logging"
)

func TestLogLevels(t *testing.T) {
	t.Cleanup(func() { SetLevel(DefaultLevel) })
	for _, tt := range []struct {
		input string
		want  logging.Level
	}{
		{"debug", logging.DEBUG},
		{"INFO", logging.INFO},
		{"WARN", logging.WARNING},
		{"Warning", logging.WARNING},
		{"error", logging.ERROR},
		{"", logging.INFO},
		{"unknown", logging.INFO},
	} {
		SetLevelWithString(tt.input)
		if got := logging.GetLevel(ModuleName); got != tt.want {
			t.Errorf("level %q = %v, want %v", tt.input, got, tt.want)
		}
	}
	SetLevel(ERROR)
	SetLevel(Level(255))
	if got := logging.GetLevel(ModuleName); got != logging.INFO {
		t.Errorf("invalid level = %v, want INFO", got)
	}
}

func TestLogOutput(t *testing.T) {
	original := GetLogger()
	t.Cleanup(func() {
		SetLogger(original)
		SetLevel(DefaultLevel)
	})
	var out bytes.Buffer
	logger := &goLoggingLogger{log: logging.MustGetLogger(ModuleName)}
	logger.log.SetBackend(logging.AddModuleLevel(logging.NewLogBackend(&out, "", 0)))
	SetLogger(logger)
	SetLevel(DEBUG)
	Debugf("debug %d", 1)
	Infof("info %d", 2)
	Warnf("warn %d", 3)
	Errorf("error %d", 4)
	for _, msg := range []string{"debug 1", "info 2", "warn 3", "error 4"} {
		if !strings.Contains(out.String(), msg) {
			t.Errorf("missing %q in %q", msg, out.String())
		}
	}
}
