package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// The log format is part of the behavioral contract: test/run-tests.sh greps
// for specific phrases. Timestamps are RFC3339 with seconds, matching `date -Is`.
//
// Concurrency note: workers log from many goroutines, so writes are serialized.
// In the bash implementation each worker was a process writing to a shared fd,
// and per-repo progress had to go to stderr because stdout was the result
// channel. Here results are returned as values, so that hazard is gone --
// stderr is used for progress purely to keep machine-readable output clean.
var logMu sync.Mutex

// secrets are redacted from every log line. The GitHub token can appear in git
// error output, and the healthcheck URL embeds a check UUID.
var (
	redactMu sync.RWMutex
	secrets  []string
)

func registerSecret(s string) {
	if s == "" {
		return
	}
	redactMu.Lock()
	secrets = append(secrets, s)
	redactMu.Unlock()
}

func redact(s string) string {
	redactMu.RLock()
	defer redactMu.RUnlock()
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	return s
}

func stamp() string {
	return time.Now().Format("2006-01-02T15:04:05-07:00")
}

func emit(w *os.File, msg string) {
	logMu.Lock()
	defer logMu.Unlock()
	fmt.Fprintf(w, "[%s] %s\n", stamp(), redact(msg))
}

func logf(format string, args ...any) {
	emit(os.Stdout, fmt.Sprintf(format, args...))
}

func warnf(format string, args ...any) {
	emit(os.Stderr, "WARN: "+fmt.Sprintf(format, args...))
}

// progressf writes per-repo progress to stderr, suppressed by QUIET.
func progressf(quiet bool, format string, args ...any) {
	if quiet {
		return
	}
	emit(os.Stderr, "  "+fmt.Sprintf(format, args...))
}

// indentBlock renders captured command output as an indented, redacted block,
// the way the shell version piped git stderr through sed.
func indentBlock(s string) string {
	s = strings.TrimRight(redact(s), "\n")
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "      " + l
	}
	return strings.Join(lines, "\n")
}

func warnBlock(s string) {
	if b := indentBlock(s); b != "" {
		logMu.Lock()
		fmt.Fprintln(os.Stderr, b)
		logMu.Unlock()
	}
}

func humanKB(kb int64) string {
	switch {
	case kb >= 1048576:
		return fmt.Sprintf("%.1f GB", float64(kb)/1048576)
	case kb >= 1024:
		return fmt.Sprintf("%.0f MB", float64(kb)/1024)
	default:
		return fmt.Sprintf("%d KB", kb)
	}
}
