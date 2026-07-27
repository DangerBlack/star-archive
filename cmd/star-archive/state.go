package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// State owns everything under STATE_DIR. Layout is part of the contract:
//
//	refs/<owner>__<repo>      sha256 of the last successfully archived ref set
//	meta/<owner>__<repo>.json local copy of the metadata in S3
//	lfs_failed/<owner>__<repo> unix timestamp of the last LFS failure
//	known_repos               repos seen in the star list last run
//	gone_repos                append-only log of disappearances
//	last_success              ISO timestamp of the last fully successful run
//	last_run                  counters from the last successful run
//	manifest.json             local copy of the catalog
type State struct {
	dir string
	mu  sync.Mutex
}

func NewState(dir string) (*State, error) {
	for _, sub := range []string{"refs", "meta", "lfs_failed"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			// A volume created by an older, root-running version of this image
			// has root-owned contents that the unprivileged user cannot write.
			// Docker seeds ownership from the image for *fresh* volumes, so this
			// only affects upgrades -- say so, because the error alone is
			// mystifying.
			if errors.Is(err, os.ErrPermission) {
				return nil, fmt.Errorf(
					"%w\n      This container runs unprivileged (uid %d). If the volume was created "+
						"by an\n      older root-running version, fix its ownership once:\n"+
						"        docker run --rm -v <volume>:/data alpine chown -R %d:%d /data",
					err, os.Getuid(), os.Getuid(), os.Getgid())
			}
			return nil, err
		}
	}
	return &State{dir: dir}, nil
}

// safeName flattens owner/repo for use as a single filename. Callers must pass
// an already-validated name.
func safeName(fullName string) string {
	return strings.ReplaceAll(fullName, "/", "__")
}

func (s *State) path(parts ...string) string {
	return filepath.Join(append([]string{s.dir}, parts...)...)
}

func (s *State) RefDigest(fullName string) (string, error) {
	b, err := os.ReadFile(s.path("refs", safeName(fullName)))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (s *State) SetRefDigest(fullName, digest string) error {
	return writeFileAtomic(s.path("refs", safeName(fullName)), []byte(digest+"\n"))
}

func (s *State) WriteMeta(fullName string, data []byte) error {
	return writeFileAtomic(s.path("meta", safeName(fullName)+".json"), data)
}

func (s *State) ReadMeta(fullName string) (*Meta, error) {
	b, err := os.ReadFile(s.path("meta", safeName(fullName)+".json"))
	if err != nil {
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// LFSCooldown reports whether this repo's LFS fetch failed recently enough that
// it should be skipped, and until when.
func (s *State) LFSCooldown(fullName string, hours int) (string, bool) {
	b, err := os.ReadFile(s.path("lfs_failed", safeName(fullName)))
	if err != nil {
		return "", false
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return "", false
	}
	until := time.Unix(ts, 0).Add(time.Duration(hours) * time.Hour)
	if time.Now().Before(until) {
		return until.Format("2006-01-02"), true
	}
	return "", false
}

func (s *State) MarkLFSFailure(fullName string) {
	writeFileAtomic(s.path("lfs_failed", safeName(fullName)),
		[]byte(strconv.FormatInt(time.Now().Unix(), 10)))
}

func (s *State) ClearLFSFailure(fullName string) {
	os.Remove(s.path("lfs_failed", safeName(fullName)))
}

func (s *State) KnownRepos() ([]string, error) {
	b, err := os.ReadFile(s.path("known_repos"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

func (s *State) SetKnownRepos(names []string) error {
	return writeFileAtomic(s.path("known_repos"), []byte(strings.Join(names, "\n")+"\n"))
}

// AppendGone records a disappearance. Append-only: this log is the history of
// every repo that has ever vanished.
func (s *State) AppendGone(fullName string, status int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(s.path("gone_repos"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s\t%s\thttp_%d\n", stamp(), fullName, status)
	return err
}

func (s *State) RecordSuccess(r RunCounters) error {
	if err := writeFileAtomic(s.path("last_success"), []byte(stamp()+"\n")); err != nil {
		return err
	}
	return writeFileAtomic(s.path("last_run"), []byte(r.Line()+"\n"))
}

// Manifest is the catalog of everything held, built from the local metadata
// copies so it also works as an offline index.
type Manifest struct {
	GeneratedAt string  `json:"generated_at"`
	RepoCount   int     `json:"repo_count"`
	Repos       []*Meta `json:"repos"`
}

func (s *State) BuildManifest() ([]byte, error) {
	entries, err := os.ReadDir(s.path("meta"))
	if err != nil {
		return json.Marshal(&Manifest{GeneratedAt: stamp(), Repos: []*Meta{}})
	}
	m := &Manifest{GeneratedAt: stamp(), Repos: []*Meta{}}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(s.path("meta", e.Name()))
		if err != nil {
			continue
		}
		var meta Meta
		if err := json.Unmarshal(b, &meta); err != nil {
			continue
		}
		m.Repos = append(m.Repos, &meta)
	}
	m.RepoCount = len(m.Repos)
	return json.MarshalIndent(m, "", "  ")
}

func (s *State) WriteManifest(data []byte) error {
	return writeFileAtomic(s.path("manifest.json"), data)
}

// RunCounters is emitted to last_run and to the health-ping body. The exact
// key=value format is asserted by test/run-tests.sh.
type RunCounters struct {
	Archived          int
	Unchanged         int
	Failed            int
	LFSFailed         int
	Filtered          int
	Invalid           int
	DeletedFromGitHub int
	DurationS         int
	DiskKB            int64
}

func (r RunCounters) Line() string {
	return fmt.Sprintf(
		"archived=%d unchanged=%d fail=%d lfs_fail=%d filtered=%d invalid=%d deleted_from_github=%d duration_s=%d disk_kb=%d",
		r.Archived, r.Unchanged, r.Failed, r.LFSFailed, r.Filtered, r.Invalid,
		r.DeletedFromGitHub, r.DurationS, r.DiskKB)
}

// Summary is the health-ping body: counters only, never git output, which can
// contain a credential.
func (r RunCounters) Summary() string {
	return fmt.Sprintf("archived=%d unchanged=%d fail=%d lfs_fail=%d deleted_from_github=%d duration_s=%d",
		r.Archived, r.Unchanged, r.Failed, r.LFSFailed, r.DeletedFromGitHub, r.DurationS)
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// dirSizeKB is the equivalent of `du -sk`.
func dirSizeKB(root string) int64 {
	var total int64
	filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total / 1024
}
