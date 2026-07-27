package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// runHealthcheck backs the container HEALTHCHECK. It exits 0 while the last
// successful run is recent enough, and non-zero once the archive has gone stale.
//
// The threshold is derived from INTERVAL_HOURS rather than hardcoded: the shell
// version used a fixed 48h, which silently disagreed with the schedule once the
// default became weekly.
//
// It reads only STATE_DIR, so it needs neither credentials nor network -- which
// matters because it runs every 15 minutes.
func runHealthcheck() int {
	stateDir := env("STATE_DIR", "/data/state")
	hours, err := envInt("INTERVAL_HOURS", 168)
	if err != nil || hours < 1 {
		hours = 168
	}
	// 2x the interval, so a single missed run is tolerated but a stalled loop
	// is caught.
	maxAge := time.Duration(hours) * 2 * time.Hour

	path := filepath.Join(stateDir, "last_success")
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: no successful run recorded (%s missing)\n", path)
		return 1
	}
	ts, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "unhealthy: cannot parse %s: %v\n", path, err)
		return 1
	}
	age := time.Since(ts)
	if age > maxAge {
		fmt.Fprintf(os.Stderr, "unhealthy: last success %s ago, over the %s threshold\n",
			age.Round(time.Minute), maxAge)
		return 1
	}
	fmt.Printf("healthy: last success %s ago\n", age.Round(time.Minute))
	return 0
}
