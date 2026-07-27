package main

import (
	"context"
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

// ---- validation -------------------------------------------------------------

// fullName goes straight into filesystem paths and S3 keys, so it must be
// exactly "owner/repo": no traversal, no absolute path, no extra segments.
var fullNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)

func validFullName(n string) bool {
	if !fullNameRe.MatchString(n) {
		return false
	}
	return !strings.Contains(n, "..")
}

func validCloneURL(u string) bool {
	return strings.HasPrefix(u, "https://github.com/")
}

// matchesAny reports whether name matches any glob. Matching is
// case-insensitive because GitHub treats owner/repo names that way.
func matchesAny(name string, patterns []string) bool {
	lower := strings.ToLower(name)
	for _, p := range patterns {
		if ok, err := path.Match(strings.ToLower(p), lower); err == nil && ok {
			return true
		}
	}
	return false
}

// Select applies the allowlist, then the denylist, then the size cap.
func (app *App) Select(repos []Repo) (selected []Repo, filtered, invalid int, estKB int64) {
	q := app.cfg.Quiet
	for _, r := range repos {
		if !validFullName(r.FullName) {
			warnf("skipping repo with unexpected name: %s", r.FullName)
			invalid++
			continue
		}
		if !validCloneURL(r.CloneURL) {
			warnf("skipping %s: unexpected clone URL %s", r.FullName, r.CloneURL)
			invalid++
			continue
		}
		if len(app.cfg.IncludeRepos) > 0 && !matchesAny(r.FullName, app.cfg.IncludeRepos) {
			filtered++
			continue
		}
		if matchesAny(r.FullName, app.cfg.ExcludeRepos) {
			progressf(q, "excluded %s", r.FullName)
			filtered++
			continue
		}
		if app.cfg.MaxRepoSizeMB > 0 && r.SizeKB > int64(app.cfg.MaxRepoSizeMB)*1024 {
			progressf(q, "too large, skipping %s (%s)", r.FullName, humanKB(r.SizeKB))
			filtered++
			continue
		}
		estKB += r.SizeKB
		selected = append(selected, r)
	}
	return selected, filtered, invalid, estKB
}

// ---- disappearance detection ------------------------------------------------

// DetectVanished is the reason this tool exists.
//
// A repo deleted from GitHub silently disappears from the starred list, exactly
// like one the user un-starred. Those two cases are indistinguishable from the
// list alone but mean completely different things, so absence is investigated
// rather than ignored -- and in neither case is anything removed from S3.
func (app *App) DetectVanished(ctx context.Context, current []string) int {
	known, err := app.st.KnownRepos()
	if err != nil {
		// First run: nothing to compare against.
		app.st.SetKnownRepos(current)
		return 0
	}

	inCurrent := make(map[string]bool, len(current))
	for _, n := range current {
		inCurrent[n] = true
	}

	vanished, deleted, unstarred := 0, 0, 0
	for _, name := range known {
		if inCurrent[name] {
			continue
		}
		vanished++

		switch status := app.gh.RepoStatus(ctx, name); status {
		case 404, 451:
			deleted++
			logf("*** %s is GONE from GitHub (HTTP %d) — the archived bundle is now the only copy.",
				name, status)
			app.st.AppendGone(name, status)
			app.tombstone(ctx, name, status)
		case 200:
			unstarred++
			logf("  %s left your star list but still exists on GitHub (un-starred). Bundle retained.",
				name)
		default:
			warnf("%s vanished from stars; could not determine status (HTTP %d). Bundle retained.",
				name, status)
		}
	}

	if vanished > 0 {
		logf("Vanished from star list: %d (%d deleted from GitHub, %d un-starred).",
			vanished, deleted, unstarred)
	}
	app.st.SetKnownRepos(current)
	return deleted
}

// tombstone marks the catalog entry so it reflects reality: the bundle is kept,
// but it is recorded as no longer obtainable from GitHub.
func (app *App) tombstone(ctx context.Context, fullName string, status int) {
	meta, err := app.st.ReadMeta(fullName)
	if err != nil {
		return
	}
	meta.Status = "gone_from_github"
	meta.GoneDetectedAt = stamp()
	meta.GoneHTTP = itoa(status)

	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return
	}
	app.st.WriteMeta(fullName, data)
	if err := app.up.PutBytes(ctx, data, app.cfg.metaKey(fullName)); err != nil {
		warnf("%s: tombstone upload failed", fullName)
	}
}
