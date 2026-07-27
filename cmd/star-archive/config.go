package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config mirrors the environment contract exactly. The names and defaults are
// part of the tool's public interface and are asserted by test/run-tests.sh --
// do not rename or re-default without updating the suite.
type Config struct {
	GitHubToken string

	S3Bucket         string
	S3Prefix         string
	S3EndpointURL    string
	S3Region         string
	S3ForcePathStyle string
	S3AccessKeyID    string
	S3SecretKey      string
	S3SessionToken   string

	// Multipart tuning. PartSize sets the ceiling on object size, because S3
	// permits at most 10,000 parts per upload.
	S3PartSizeMB        int
	S3UploadConcurrency int

	Dest     string
	WorkDir  string
	StateDir string

	IntervalHours int
	RunOnce       bool
	DryRun        bool
	Jobs          int
	Quiet         bool

	HTTPTimeout     int
	LsRemoteTimeout int
	GitTimeout      int
	LFSTimeout      int
	MaxRetries      int
	MaxPages        int
	MaxRateWaits    int

	IncludeRepos  []string
	ExcludeRepos  []string
	MaxRepoSizeMB int

	MirrorLFS          bool
	LFSRetryAfterHours int

	// MinFreeMB is the headroom below which a run refuses to start.
	MinFreeMB int

	HealthcheckURL     string
	HealthcheckStyle   string
	HealthcheckTimeout int

	// DeleteRemoved is read only so we can refuse it loudly. This tool never
	// deletes: a repo deleted from GitHub also vanishes from the starred list,
	// so pruning un-starred repos would destroy the last copy of exactly what
	// we are protecting.
	DeleteRemovedRequested bool
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) (int, error) {
	raw := env(key, "")
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer, got %q", key, raw)
	}
	return n, nil
}

func envBool(key string, def bool) bool {
	raw := strings.ToLower(env(key, ""))
	switch raw {
	case "":
		return def
	case "true", "1", "yes":
		return true
	default:
		return false
	}
}

// splitPatterns accepts comma- or space-separated glob lists.
func splitPatterns(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func LoadConfig() (*Config, error) {
	c := &Config{}

	c.GitHubToken = env("GITHUB_TOKEN", "")
	if c.GitHubToken == "" {
		return nil, fmt.Errorf("Set GITHUB_TOKEN (a GitHub PAT with read access)")
	}
	c.S3Bucket = env("S3_BUCKET", "")
	if c.S3Bucket == "" {
		return nil, fmt.Errorf("Set S3_BUCKET (e.g. my-backup-bucket)")
	}

	c.S3Prefix = env("S3_PREFIX", "github-stars")
	c.S3EndpointURL = env("S3_ENDPOINT_URL", "")
	c.S3Region = env("S3_REGION", "us-east-1")
	c.S3ForcePathStyle = env("S3_FORCE_PATH_STYLE", "auto")
	c.S3AccessKeyID = env("S3_ACCESS_KEY_ID", "")
	c.S3SecretKey = env("S3_SECRET_ACCESS_KEY", "")
	c.S3SessionToken = env("S3_SESSION_TOKEN", "")

	var err0 error

	if c.S3PartSizeMB, err0 = envInt("S3_PART_SIZE_MB", 64); err0 != nil {
		return nil, err0
	}
	if c.S3PartSizeMB < 5 {
		// S3's minimum part size; smaller values are rejected by the API.
		c.S3PartSizeMB = 5
	}
	if c.S3UploadConcurrency, err0 = envInt("S3_UPLOAD_CONCURRENCY", 4); err0 != nil {
		return nil, err0
	}
	if c.S3UploadConcurrency < 1 {
		c.S3UploadConcurrency = 1
	}

	c.Dest = env("DEST", "/data/repos")
	c.WorkDir = env("WORK_DIR", "/data/work")
	c.StateDir = env("STATE_DIR", "/data/state")

	var err error
	// Weekly by default: the risk being defended against is a repo
	// disappearing, not the archive being a few days stale.
	if c.IntervalHours, err = envInt("INTERVAL_HOURS", 168); err != nil {
		return nil, err
	}
	c.RunOnce = envBool("RUN_ONCE", false)
	c.DryRun = envBool("DRY_RUN", false)
	if c.Jobs, err = envInt("JOBS", 4); err != nil {
		return nil, err
	}
	c.Quiet = envBool("QUIET", false)

	if c.HTTPTimeout, err = envInt("HTTP_TIMEOUT", 60); err != nil {
		return nil, err
	}
	if c.LsRemoteTimeout, err = envInt("LSREMOTE_TIMEOUT", 120); err != nil {
		return nil, err
	}
	if c.GitTimeout, err = envInt("GIT_TIMEOUT", 3600); err != nil {
		return nil, err
	}
	if c.LFSTimeout, err = envInt("LFS_TIMEOUT", 900); err != nil {
		return nil, err
	}
	if c.MaxRetries, err = envInt("MAX_RETRIES", 4); err != nil {
		return nil, err
	}
	if c.MaxPages, err = envInt("MAX_PAGES", 200); err != nil {
		return nil, err
	}
	if c.MaxRateWaits, err = envInt("MAX_RATE_WAITS", 6); err != nil {
		return nil, err
	}

	c.IncludeRepos = splitPatterns(env("INCLUDE_REPOS", ""))
	c.ExcludeRepos = splitPatterns(env("EXCLUDE_REPOS", ""))
	if c.MaxRepoSizeMB, err = envInt("MAX_REPO_SIZE_MB", 0); err != nil {
		return nil, err
	}

	if c.MinFreeMB, err = envInt("MIN_FREE_MB", defaultMinFreeMB); err != nil {
		return nil, err
	}

	c.MirrorLFS = envBool("MIRROR_LFS", false)
	if c.LFSRetryAfterHours, err = envInt("LFS_RETRY_AFTER_HOURS", 168); err != nil {
		return nil, err
	}

	c.HealthcheckURL = env("HEALTHCHECK_URL", "")
	c.HealthcheckStyle = env("HEALTHCHECK_STYLE", "healthchecks")
	if c.HealthcheckTimeout, err = envInt("HEALTHCHECK_TIMEOUT", 10); err != nil {
		return nil, err
	}
	switch c.HealthcheckStyle {
	case "healthchecks", "simple":
	default:
		return nil, fmt.Errorf("HEALTHCHECK_STYLE must be 'healthchecks' or 'simple', got %q",
			c.HealthcheckStyle)
	}

	c.DeleteRemovedRequested = envBool("DELETE_REMOVED", false)

	if c.Jobs < 1 {
		c.Jobs = 1
	}
	if c.IntervalHours < 1 {
		c.IntervalHours = 1
	}
	return c, nil
}

// UsePathStyle reports whether to address the bucket path-style. Most
// S3-compatible providers require it; real AWS S3 does not.
func (c *Config) UsePathStyle() bool {
	switch c.S3ForcePathStyle {
	case "true":
		return true
	case "false":
		return false
	default: // "auto"
		return c.S3EndpointURL != ""
	}
}

func (c *Config) bundleKey(fullName string) string {
	return fmt.Sprintf("%s/bundles/%s.bundle", c.S3Prefix, fullName)
}

func (c *Config) metaKey(fullName string) string {
	return fmt.Sprintf("%s/meta/%s.json", c.S3Prefix, fullName)
}

func (c *Config) manifestKey() string {
	return c.S3Prefix + "/manifest.json"
}

func (c *Config) lfsKeyPrefix(fullName string) string {
	return fmt.Sprintf("%s/lfs/%s", c.S3Prefix, fullName)
}
