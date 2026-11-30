package raft

import (
	"bytes"
	"strings"
	"testing"

	"github.com/malivvan/tempest/internal/raft/hclog"
)

// TestGetOrCreateLoggerUsesConfiguredName covers the small internal extension
// cluster uses to keep its historical "cluster" logger name while letting raft
// construct the logger.
func TestGetOrCreateLoggerUsesConfiguredName(t *testing.T) {
	var buf bytes.Buffer
	cfg := &Config{
		LogOutput:  &buf,
		LogLevel:   "INFO",
		LoggerName: "custom",
	}

	logger := cfg.getOrCreateLogger()
	if logger.Name() != "custom" {
		t.Fatalf("logger name = %q, want custom", logger.Name())
	}
	logger.Info("hello")
	if !strings.Contains(buf.String(), "[INFO]  custom: hello") {
		t.Fatalf("log output = %q, want the custom logger name and info level", buf.String())
	}
}

// TestGetOrCreateLoggerDefaultsName pins the default when no name is supplied.
func TestGetOrCreateLoggerDefaultsName(t *testing.T) {
	var buf bytes.Buffer
	cfg := &Config{LogOutput: &buf, LogLevel: "INFO"}

	logger := cfg.getOrCreateLogger()
	if logger.Name() != "raft" {
		t.Fatalf("logger name = %q, want raft", logger.Name())
	}
}

// TestGetOrCreateLoggerKeepsCustomLogger pins that a supplied logger wins and
// that no default output or name is applied over it.
func TestGetOrCreateLoggerKeepsCustomLogger(t *testing.T) {
	var buf bytes.Buffer
	logger := hclog.NewNullLogger()
	cfg := &Config{Logger: logger, LogOutput: &buf}

	if got := cfg.getOrCreateLogger(); got != logger {
		t.Fatalf("getOrCreateLogger returned %T, want the supplied logger", got)
	}
	if buf.Len() != 0 {
		t.Fatalf("supplied logger must not be replaced; output = %q", buf.String())
	}
}
