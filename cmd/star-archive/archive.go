package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Status is a worker's verdict for one repo. Unlike the shell version -- where
// workers printed "OK"/"FAIL" to stdout and the parent recovered them with
// `grep -c` -- this is a typed value, so logging and results cannot collide.
type Status int

const (
	StatusArchived  Status = iota // changed (or new) and successfully uploaded
	StatusUnchanged               // refs identical to last run; nothing done
	StatusFailed                  // mirror, bundle, verify or upload failed
	StatusLFSFailed               // git history archived, but LFS payload missing
)

type Result struct {
	Repo   Repo
	Status Status
}

// Archiver turns one repo into one verified bundle in S3.
type Archiver struct {
	cfg *Config
	up  *Uploader
	st  *State
}

func NewArchiver(c *Config, up *Uploader, st *State) *Archiver {
	return &Archiver{cfg: c, up: up, st: st}
}

// runGit executes git with a timeout, returning combined output.
func runGit(ctx context.Context, timeout int, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	// Config is passed per-invocation rather than written to a global file, so
	// the tool needs no writable HOME. GIT_TERMINAL_PROMPT=0 makes a credential
	// failure an error instead of a hang.
	full := append(gitConfigArgs(), args...)
	cmd := exec.CommandContext(cctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if cctx.Err() == context.DeadlineExceeded {
		return buf.String(), fmt.Errorf("timed out after %ds", timeout)
	}
	return buf.String(), err
}

// refDigests hashes the remote's advertised refs two ways. This is the change
// detector: ls-remote needs no local objects, so dormant repos cost nothing.
//
// canonical sorts the lines first. Git does not guarantee the order in which a
// server advertises refs, and it can differ across protocol versions or
// server-side changes. Hashing raw output would then yield a new digest for an
// unchanged repo, so every repo would look changed on every run -- re-bundling
// and re-uploading everything forever, indistinguishable from the skip feature
// being broken.
//
// raw is the digest of the unsorted output, which is what versions before this
// change stored. It is returned so an existing archive still matches and is not
// needlessly re-uploaded; see the migration note in Archive.
func (a *Archiver) refDigests(ctx context.Context, cloneURL string) (canonical, raw, out string, err error) {
	out, err = runGit(ctx, a.cfg.LsRemoteTimeout, "ls-remote", cloneURL)
	if err != nil {
		return "", "", out, err
	}

	rawSum := sha256.Sum256([]byte(out))
	raw = hex.EncodeToString(rawSum[:])

	lines := strings.Split(strings.TrimSpace(out), "\n")
	cleaned := make([]string, 0, len(lines))
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			cleaned = append(cleaned, l)
		}
	}
	sort.Strings(cleaned)
	canonSum := sha256.Sum256([]byte(strings.Join(cleaned, "\n")))
	canonical = hex.EncodeToString(canonSum[:])

	return canonical, raw, out, nil
}

func (a *Archiver) mirrorPath(fullName string) string {
	return filepath.Join(a.cfg.Dest, fullName+".git")
}

// Archive processes a single repo end to end.
func (a *Archiver) Archive(ctx context.Context, r Repo) Status {
	q := a.cfg.Quiet
	target := a.mirrorPath(r.FullName)

	// --- 1. change detection ---
	digest, rawDigest, out, err := a.refDigests(ctx, r.CloneURL)
	if err != nil {
		warnf("%s: ls-remote failed", r.FullName)
		warnBlock(out)
		return StatusFailed
	}
	prev, _ := a.st.RefDigest(r.FullName)
	if prev != "" && (prev == digest || prev == rawDigest) {
		// Accepting rawDigest too keeps this change free to adopt: an archive
		// recorded by an earlier version stored the unsorted hash, and without
		// this every repo would be re-bundled and re-uploaded once. Rewrite it
		// in canonical form so the fallback is needed only once per repo.
		if prev != digest {
			if err := a.st.SetRefDigest(r.FullName, digest); err != nil {
				warnf("%s: could not migrate ref digest: %v", r.FullName, err)
			}
		}
		progressf(q, "unchanged %s", r.FullName)
		return StatusUnchanged
	}

	if a.cfg.DryRun {
		progressf(q, "DRY_RUN: would bundle+upload %s", r.FullName)
		return StatusUnchanged
	}

	// --- 2. mirror (incremental when we already hold it) ---
	if err := a.mirror(ctx, r, target); err != nil {
		return StatusFailed
	}

	// Keeps the mirror tidy: collapses loose refs into packed-refs.
	runGit(ctx, 120, "--git-dir="+target, "pack-refs", "--all")

	// --- 3. bundle, and verify before trusting it ---
	if err := os.MkdirAll(a.cfg.WorkDir, 0o755); err != nil {
		warnf("%s: cannot create work dir: %v", r.FullName, err)
		return StatusFailed
	}
	bundle := filepath.Join(a.cfg.WorkDir,
		strings.ReplaceAll(r.FullName, "/", "__")+".bundle")
	defer func() {
		os.Remove(bundle)
		// git creates "<bundle>.lock" while writing and removes it on success.
		// Clear it on the failure path too, or the next run cannot bundle this
		// repo at all.
		os.Remove(bundle + ".lock")
	}()

	if out, err := runGit(ctx, a.cfg.GitTimeout,
		"--git-dir="+target, "bundle", "create", bundle, "--all"); err != nil {
		low := strings.ToLower(out)
		if strings.Contains(low, "empty bundle") || strings.Contains(low, "does not have any commits") {
			progressf(q, "empty repo, nothing to bundle: %s", r.FullName)
			return StatusUnchanged
		}
		warnf("%s: bundle creation failed", r.FullName)
		warnBlock(out)
		return StatusFailed
	}

	// A backup you have not verified is a rumour. Needs --git-dir: `git bundle
	// verify` requires a repository to resolve prerequisites against.
	if out, err := runGit(ctx, a.cfg.GitTimeout,
		"--git-dir="+target, "bundle", "verify", bundle); err != nil {
		warnf("%s: bundle FAILED verification; not uploading", r.FullName)
		warnBlock(out)
		return StatusFailed
	}

	// --- 4. upload bundle, then metadata ---
	if err := a.up.PutFile(ctx, bundle, a.cfg.bundleKey(r.FullName)); err != nil {
		warnf("%s: bundle upload failed: %v", r.FullName, err)
		return StatusFailed
	}
	var bundleKB int64
	if fi, err := os.Stat(bundle); err == nil {
		bundleKB = fi.Size() / 1024
	}
	progressf(q, "stored %s (%s bundle)", r.FullName, humanKB(bundleKB))

	meta := r.Meta()
	meta.BackedUpAt = stamp()
	meta.RefDigest = digest
	meta.BundleKB = bundleKB
	if data, err := json.MarshalIndent(meta, "", "  "); err == nil {
		if err := a.up.PutBytes(ctx, data, a.cfg.metaKey(r.FullName)); err != nil {
			warnf("%s: metadata upload failed (bundle is safe): %v", r.FullName, err)
		} else {
			a.st.WriteMeta(r.FullName, data)
		}
	}

	// --- 5. LFS, if enabled. Bundles never contain LFS objects. ---
	if a.cfg.MirrorLFS {
		if st := a.archiveLFS(ctx, r, target); st == StatusLFSFailed {
			return StatusLFSFailed
		}
	}

	// Written last, and only on success: a failed upload leaves the old digest
	// so the repo is retried next run rather than considered current.
	if err := a.st.SetRefDigest(r.FullName, digest); err != nil {
		warnf("%s: could not record ref digest: %v", r.FullName, err)
	}
	return StatusArchived
}

func (a *Archiver) mirror(ctx context.Context, r Repo, target string) error {
	q := a.cfg.Quiet
	delay := 5 * time.Second

	for attempt := 1; ; attempt++ {
		var out string
		var err error

		if _, statErr := os.Stat(target); statErr == nil {
			progressf(q, "update %s", r.FullName)
			out, err = runGit(ctx, a.cfg.GitTimeout,
				"--git-dir="+target, "remote", "update", "--prune")
		} else {
			if mkErr := os.MkdirAll(filepath.Dir(target), 0o755); mkErr != nil {
				warnf("%s: %v", r.FullName, mkErr)
				return mkErr
			}
			progressf(q, "clone  %s", r.FullName)
			out, err = runGit(ctx, a.cfg.GitTimeout,
				"clone", "--quiet", "--mirror", r.CloneURL, target)
			if err != nil {
				// A partial clone would be mistaken for a valid mirror next run.
				os.RemoveAll(target)
			}
		}

		if err == nil {
			return nil
		}
		if attempt >= a.cfg.MaxRetries {
			warnf("%s: git failed after %d attempts", r.FullName, attempt)
			warnBlock(out)
			return err
		}
		if serr := sleepCtx(ctx, delay); serr != nil {
			return serr
		}
		delay *= 2
	}
}

// archiveLFS fetches and uploads LFS objects. A repo whose OWNER has exhausted
// their LFS budget fails forever and there is nothing we can do about it, so
// failures go on a cooldown instead of being retried every run.
func (a *Archiver) archiveLFS(ctx context.Context, r Repo, target string) Status {
	q := a.cfg.Quiet

	if until, ok := a.st.LFSCooldown(r.FullName, a.cfg.LFSRetryAfterHours); ok {
		progressf(q, "lfs on cooldown until %s, skipping: %s", until, r.FullName)
		return StatusArchived
	}

	out, err := runGit(ctx, a.cfg.LFSTimeout, "--git-dir="+target, "lfs", "fetch", "--all")
	if err != nil {
		warnf("%s: git-lfs fetch failed; LFS payload not backed up", r.FullName)
		warnBlock(out)
		a.st.MarkLFSFailure(r.FullName)
		// Git history IS safely archived, so this is reported separately rather
		// than hidden inside the failure count.
		return StatusLFSFailed
	}
	a.st.ClearLFSFailure(r.FullName)

	objs := filepath.Join(target, "lfs", "objects")
	if _, err := os.Stat(objs); err == nil {
		if err := a.up.PutTree(ctx, objs, a.cfg.lfsKeyPrefix(r.FullName)); err != nil {
			warnf("%s: LFS object upload had errors: %v", r.FullName, err)
		}
	}
	return StatusArchived
}
