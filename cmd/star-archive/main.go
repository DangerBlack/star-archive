package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// exit is a variable so tests can intercept it.
var exit = os.Exit

func emitFatal(msg string) { emit(os.Stderr, "FATAL: "+msg) }

func itoa(i int) string { return strconv.Itoa(i) }

type App struct {
	cfg *Config
	gh  *GitHub
	up  *Uploader
	st  *State
	arc *Archiver
	hc  *Health
}

func main() {
	// -healthcheck is a self-contained probe for the container HEALTHCHECK: it
	// reads STATE_DIR only, so it needs no credentials and no network.
	for _, a := range os.Args[1:] {
		if a == "-healthcheck" || a == "--healthcheck" {
			exit(runHealthcheck())
			return
		}
	}

	cfg, err := LoadConfig()
	if err != nil {
		// No health pinger yet, so this cannot ping -- and must not try, since a
		// bad HEALTHCHECK_STYLE is one of the things that lands here.
		emitFatal(err.Error())
		exit(1)
		return
	}

	hc := NewHealth(cfg)

	// This tool never deletes from S3. A repo deleted from GitHub also vanishes
	// from the starred list, so pruning un-starred repos would erase the last
	// copy of precisely what we are protecting.
	if cfg.DeleteRemovedRequested {
		warnf("DELETE_REMOVED=true is IGNORED: deleting un-starred repos would erase the")
		warnf("backup of any repo GitHub removes, which is what this tool exists to prevent.")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := NewState(cfg.StateDir)
	if err != nil {
		hc.fatal("cannot prepare state dir %s: %v", cfg.StateDir, err)
		return
	}
	up, err := NewUploader(ctx, cfg)
	if err != nil {
		hc.fatal("%v", err)
		return
	}

	app := &App{cfg: cfg, gh: NewGitHub(cfg), up: up, st: st, hc: hc}
	app.arc = NewArchiver(cfg, up, st)

	if hc.Enabled() {
		logf("Health pings enabled (style: %s).", cfg.HealthcheckStyle)
	}

	rc := app.doRun(ctx)
	if cfg.RunOnce {
		exit(rc)
		return
	}

	for {
		// Schedule from the interval boundary, not from "after the work
		// finished", so a slow run doesn't drift the next one later and later.
		interval := time.Duration(cfg.IntervalHours) * time.Hour
		now := time.Now()
		next := now.Truncate(interval).Add(interval)
		wait := time.Until(next)
		if wait < time.Minute {
			wait += interval
		}
		logf("Sleeping %ds until next run...", int(wait.Seconds()))

		select {
		case <-ctx.Done():
			logf("Received shutdown signal; exiting.")
			exit(0)
			return
		case <-time.After(wait):
		}
		app.doRun(ctx)
	}
}

// doRun wraps one run with health pings so every exit path reports exactly
// once. A fatal error inside pings /fail and exits before reaching here, which
// is what prevents a double report.
func (app *App) doRun(ctx context.Context) int {
	app.hc.Ping("start", "")

	counters, err := app.run(ctx)
	if err != nil {
		var fe *fatalError
		if errors.As(err, &fe) {
			app.hc.fatal("%s", fe.msg)
			return 1
		}
		if ctx.Err() != nil {
			logf("Received shutdown signal; exiting.")
			return 0
		}
		// A runAbort has already explained itself to the user; warning again
		// here would print the same sentence twice.
		var ab *runAbort
		if !errors.As(err, &ab) {
			warnf("%v", err)
		}
		app.hc.Ping("fail", err.Error())
		return 1
	}
	app.hc.Ping("", counters.Summary())
	return 0
}

// runAbort is a non-fatal run failure: reported, pinged, but not a crash.
type runAbort struct{ msg string }

func (e *runAbort) Error() string { return e.msg }

func (app *App) run(ctx context.Context) (RunCounters, error) {
	started := time.Now()
	var counters RunCounters
	cfg := app.cfg

	for _, d := range []string{cfg.Dest, cfg.WorkDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return counters, fmt.Errorf("creating %s: %w", d, err)
		}
	}
	// Leftovers from a killed run -- including git's .bundle.lock -- would
	// otherwise block those repos on every subsequent run.
	cleanWorkDir(cfg.WorkDir)

	// Fail cleanly on a nearly-full volume rather than discovering it partway
	// through a clone. Last run's archive stays intact either way.
	if !cfg.DryRun {
		if err := checkDiskSpace(cfg.Dest, cfg.MinFreeMB); err != nil {
			warnf("%v", err)
			return counters, &runAbort{err.Error()}
		}
	}

	logf("Fetching starred repositories...")
	repos, err := app.gh.Starred(ctx)
	if err != nil {
		return counters, err
	}
	logf("Found %d starred repositories.", len(repos))
	if len(repos) == 0 {
		warnf("Star list is empty; doing nothing (never treated as 'delete everything').")
		return counters, &runAbort{"star list empty; run aborted"}
	}

	selected, filtered, invalid, estKB := app.Select(repos)
	counters.Filtered = filtered
	counters.Invalid = invalid

	// Every validly-named starred repo counts as "currently on GitHub", even if
	// a filter excluded it from archiving -- otherwise excluding a repo would
	// look like it had vanished.
	current := make([]string, 0, len(repos))
	for _, r := range repos {
		if validFullName(r.FullName) && validCloneURL(r.CloneURL) {
			current = append(current, r.FullName)
		}
	}

	if filtered+invalid > 0 {
		logf("Selected %d of %d repos (%d filtered, %d invalid).",
			len(selected), len(repos), filtered, invalid)
	}
	if len(selected) == 0 {
		warnf("No repos selected out of %d starred; check INCLUDE_REPOS/EXCLUDE_REPOS/MAX_REPO_SIZE_MB.",
			len(repos))
		return counters, &runAbort{fmt.Sprintf("no repos selected out of %d starred", len(repos))}
	}

	if cfg.DryRun {
		logf("DRY_RUN: %d repos selected; GitHub reports %s of git data.",
			len(selected), humanKB(estKB))
		logf("DRY_RUN: local mirrors will use about that much in %s.", cfg.Dest)
		logf("DRY_RUN: S3 gets one bundle per repo under s3://%s/%s/bundles/",
			cfg.S3Bucket, cfg.S3Prefix)
		logf("DRY_RUN: probing which repos actually changed (no clones, no uploads)...")
	}

	logf("Processing %d repos with %d workers (unchanged repos are skipped)...",
		len(selected), cfg.Jobs)
	results := app.archiveAll(ctx, selected)

	for _, r := range results {
		switch r.Status {
		case StatusArchived:
			counters.Archived++
		case StatusUnchanged:
			counters.Unchanged++
		case StatusFailed:
			counters.Failed++
		case StatusLFSFailed:
			counters.LFSFailed++
		}
	}
	logf("Archived %d changed, skipped %d unchanged, %d failed, %d LFS-incomplete.",
		counters.Archived, counters.Unchanged, counters.Failed, counters.LFSFailed)

	// Every dispatched repo must report exactly once.
	if len(results) != len(selected) {
		warnf("worker pool unaccounted for: %d results != %d dispatched",
			len(results), len(selected))
		return counters, &runAbort{"worker pool unaccounted for; run not recorded as successful"}
	}
	if ctx.Err() != nil {
		return counters, ctx.Err()
	}

	counters.DeletedFromGitHub = app.DetectVanished(ctx, current)

	if cfg.DryRun {
		return counters, nil
	}

	if data, err := app.st.BuildManifest(); err == nil {
		if err := app.up.PutBytes(ctx, data, cfg.manifestKey()); err != nil {
			warnf("manifest upload failed (bundles are safe): %v", err)
		}
		app.st.WriteManifest(data)
	}

	warnIfLowDisk(cfg.Dest, cfg.MinFreeMB)
	counters.DurationS = int(time.Since(started).Seconds())
	counters.DiskKB = dirSizeKB(cfg.Dest)
	if err := app.st.RecordSuccess(counters); err != nil {
		warnf("could not write state files: %v", err)
	}
	logf("Done in %ds. Local mirrors: %s.", counters.DurationS, humanKB(counters.DiskKB))
	return counters, nil
}

// archiveAll runs the archiver over every repo with a bounded worker pool.
func (app *App) archiveAll(ctx context.Context, repos []Repo) []Result {
	sem := make(chan struct{}, app.cfg.Jobs)
	results := make([]Result, len(repos))
	var wg sync.WaitGroup

	for i, r := range repos {
		wg.Add(1)
		go func(i int, r Repo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if ctx.Err() != nil {
				results[i] = Result{Repo: r, Status: StatusFailed}
				return
			}
			// A panic in one worker must not take down the run or silently
			// lose a slot in the results.
			defer func() {
				if p := recover(); p != nil {
					warnf("%s: internal error: %v", r.FullName, p)
					results[i] = Result{Repo: r, Status: StatusFailed}
				}
			}()
			results[i] = Result{Repo: r, Status: app.arc.Archive(ctx, r)}
		}(i, r)
	}
	wg.Wait()
	return results
}

// cleanWorkDir empties the scratch directory at the start of a run.
//
// Everything here is disposable, so it removes ALL files rather than matching
// "*.bundle". That matters: a run killed mid-bundle leaves git's
// "<name>.bundle.lock" behind, which does not match that suffix, and git then
// refuses to create the bundle again -- "Unable to create ... .lock: File
// exists" -- permanently blocking that repo until someone cleans up by hand.
func cleanWorkDir(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			removed++
		}
	}
	if removed > 0 {
		// Worth saying out loud: it means the previous run did not finish cleanly.
		warnf("cleared %d leftover file(s) from %s (previous run ended abruptly)",
			removed, dir)
	}
}
