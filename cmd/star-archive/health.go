package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Health is an optional dead-man's switch. It catches the one failure mode a
// container HEALTHCHECK cannot: the job never running at all.
//
// Invariants, all asserted by test/run-tests.sh:
//   - Ping never affects the run's outcome. A monitoring failure is not a
//     backup failure.
//   - Fatal errors ping /fail before exiting, so you don't wait out the
//     monitor's grace period.
//   - Exactly one terminal ping per run.
//   - The URL is a secret (it embeds the check UUID) and is never logged.
//   - Bodies carry counters only, never git output, which can contain a token.
type Health struct {
	url     string
	style   string
	timeout time.Duration
	client  *http.Client
}

func NewHealth(c *Config) *Health {
	registerSecret(c.HealthcheckURL)
	return &Health{
		url:     strings.TrimRight(c.HealthcheckURL, "/"),
		style:   c.HealthcheckStyle,
		timeout: time.Duration(c.HealthcheckTimeout) * time.Second,
		client:  &http.Client{Timeout: time.Duration(c.HealthcheckTimeout) * time.Second},
	}
}

func (h *Health) Enabled() bool { return h.url != "" }

// Ping sends one event: "start", "fail", or "" for success.
func (h *Health) Ping(event, body string) {
	if !h.Enabled() {
		return
	}
	url := h.url
	switch h.style {
	case "healthchecks":
		if event != "" {
			url = url + "/" + event
		}
	case "simple":
		// Only the success ping carries meaning; silence is the down signal.
		if event != "" {
			return
		}
	}

	label := event
	if label == "" {
		label = "success"
	}

	ctx, cancel := context.WithTimeout(context.Background(), h.timeout)
	defer cancel()

	var req *http.Request
	var err error
	if body != "" {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	}
	if err != nil {
		warnf("health ping failed (%s); the backup itself is unaffected", label)
		return
	}
	req.Header.Set("User-Agent", "github-star-backup")

	resp, err := h.client.Do(req)
	if err != nil {
		warnf("health ping failed (%s); the backup itself is unaffected", label)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		warnf("health ping failed (%s); the backup itself is unaffected", label)
		return
	}
	logf("health ping sent (%s)", label)
}

// fatal logs, pings /fail, and exits 1. Ordering matters: pinging before exit
// is what makes a bad token report immediately instead of after the grace
// period. Because this exits, the caller's terminal ping never runs, which is
// what guarantees exactly one terminal ping.
func (h *Health) fatal(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	emitFatal(msg)
	h.Ping("fail", "FATAL: "+msg)
	exit(1)
}
