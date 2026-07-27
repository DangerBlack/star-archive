package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Repo is the subset of GitHub's repository payload we keep. Metadata matters:
// when a repo is deleted, its description and topics die with it, and a bundle
// alone won't tell you what "randomuser/tool" was.
type Repo struct {
	FullName        string   `json:"full_name"`
	HTMLURL         string   `json:"html_url"`
	CloneURL        string   `json:"clone_url"`
	Description     *string  `json:"description"`
	Topics          []string `json:"topics"`
	Language        *string  `json:"language"`
	StargazersCount int      `json:"stargazers_count"`
	ForksCount      int      `json:"forks_count"`
	DefaultBranch   string   `json:"default_branch"`
	Fork            bool     `json:"fork"`
	Archived        bool     `json:"archived"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	PushedAt        string   `json:"pushed_at"`
	SizeKB          int64    `json:"size"`
	Homepage        *string  `json:"homepage"`

	License *struct {
		SPDXID *string `json:"spdx_id"`
	} `json:"license"`
	Owner *struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// Meta is what gets written to S3 alongside the bundle. Field names are part of
// the contract (the test suite reads them out of manifest.json).
type Meta struct {
	FullName        string   `json:"full_name"`
	HTMLURL         string   `json:"html_url"`
	Description     *string  `json:"description"`
	Topics          []string `json:"topics"`
	Language        *string  `json:"language"`
	License         *string  `json:"license"`
	StargazersCount int      `json:"stargazers_count"`
	ForksCount      int      `json:"forks_count"`
	DefaultBranch   string   `json:"default_branch"`
	Fork            bool     `json:"fork"`
	Archived        bool     `json:"archived"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
	PushedAt        string   `json:"pushed_at"`
	SizeKB          int64    `json:"size"`
	Homepage        *string  `json:"homepage"`
	Owner           string   `json:"owner"`

	// Added by this tool.
	BackedUpAt     string `json:"backed_up_at,omitempty"`
	RefDigest      string `json:"ref_digest,omitempty"`
	BundleKB       int64  `json:"bundle_kb,omitempty"`
	Status         string `json:"status"`
	GoneDetectedAt string `json:"gone_detected_at,omitempty"`
	GoneHTTP       string `json:"gone_http,omitempty"`
}

func (r *Repo) Meta() *Meta {
	m := &Meta{
		FullName: r.FullName, HTMLURL: r.HTMLURL, Description: r.Description,
		Topics: r.Topics, Language: r.Language, StargazersCount: r.StargazersCount,
		ForksCount: r.ForksCount, DefaultBranch: r.DefaultBranch, Fork: r.Fork,
		Archived: r.Archived, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		PushedAt: r.PushedAt, SizeKB: r.SizeKB, Homepage: r.Homepage,
		Status: "present",
	}
	if r.Topics == nil {
		m.Topics = []string{}
	}
	if r.License != nil {
		m.License = r.License.SPDXID
	}
	if r.Owner != nil {
		m.Owner = r.Owner.Login
	}
	return m
}

// fatalError signals an unrecoverable API condition. It carries the message the
// contract requires; main turns it into a FATAL log plus a /fail ping.
type fatalError struct{ msg string }

func (e *fatalError) Error() string { return e.msg }

type GitHub struct {
	token   string
	client  *http.Client
	cfg     *Config
	apiBase string
}

func NewGitHub(c *Config) *GitHub {
	registerSecret(c.GitHubToken)
	base := env("GITHUB_API_BASE", "https://api.github.com")
	return &GitHub{
		token:   c.GitHubToken,
		cfg:     c,
		apiBase: strings.TrimRight(base, "/"),
		client:  &http.Client{Timeout: time.Duration(c.HTTPTimeout) * time.Second},
	}
}

func (g *GitHub) newRequest(ctx context.Context, url string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return req, nil
}

// get fetches one URL, honoring Retry-After / x-ratelimit-reset and retrying
// transient failures. Auth errors are fatal because retrying cannot help.
func (g *GitHub) get(ctx context.Context, url string) ([]byte, error) {
	attempt := 1
	delay := 5 * time.Second
	waits := 0

	for {
		req, err := g.newRequest(ctx, url)
		if err != nil {
			return nil, err
		}
		resp, err := g.client.Do(req)

		var status int
		var body []byte
		var hdr http.Header
		if err == nil {
			status = resp.StatusCode
			hdr = resp.Header
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}

		switch status {
		case http.StatusOK:
			return body, nil
		case http.StatusUnauthorized:
			return nil, &fatalError{"GitHub returned 401 — GITHUB_TOKEN is invalid or expired."}
		case http.StatusForbidden, http.StatusTooManyRequests:
			wait := rateLimitWait(hdr)
			if wait > 0 {
				if wait > time.Hour {
					return nil, &fatalError{fmt.Sprintf(
						"Rate limit reset is %ds away; giving up.", int(wait.Seconds()))}
				}
				waits++
				// Without a cap, an endpoint that throttles persistently hangs
				// the run forever and the schedule never advances.
				if waits > g.cfg.MaxRateWaits {
					return nil, &fatalError{fmt.Sprintf(
						"Still rate limited after %d waits; giving up this run.", g.cfg.MaxRateWaits)}
				}
				warnf("Rate limited by GitHub; waiting %ds (%d/%d)...",
					int(wait.Seconds()), waits, g.cfg.MaxRateWaits)
				if err := sleepCtx(ctx, wait); err != nil {
					return nil, err
				}
				continue
			}
			return nil, &fatalError{"GitHub returned 403 — token lacks the required scope for " + url}
		case http.StatusNotFound:
			return nil, &fatalError{"GitHub returned 404 for " + url}
		}

		// Network errors and 5xx: back off and retry.
		if attempt >= g.cfg.MaxRetries {
			return nil, &fatalError{fmt.Sprintf(
				"GitHub API failed after %d attempts (last status %d)", attempt, status)}
		}
		warnf("GitHub API status %d; retrying in %ds", status, int(delay.Seconds()))
		attempt++
		if err := sleepCtx(ctx, delay); err != nil {
			return nil, err
		}
		delay *= 2
	}
}

func rateLimitWait(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	if ra := h.Get("Retry-After"); ra != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if rs := h.Get("X-RateLimit-Reset"); rs != "" {
			if n, err := strconv.ParseInt(strings.TrimSpace(rs), 10, 64); err == nil {
				d := time.Until(time.Unix(n, 0)) + 5*time.Second
				if d > 0 {
					return d
				}
			}
		}
	}
	return 0
}

// Starred returns every starred repo across all pages.
func (g *GitHub) Starred(ctx context.Context) ([]Repo, error) {
	var all []Repo
	for page := 1; page <= g.cfg.MaxPages; page++ {
		url := fmt.Sprintf("%s/user/starred?per_page=100&page=%d", g.apiBase, page)
		body, err := g.get(ctx, url)
		if err != nil {
			return nil, err
		}

		// The response must be an ARRAY. An error *object* also has a length,
		// which is what made the original shell pagination loop non-terminating.
		var probe any
		if err := json.Unmarshal(body, &probe); err != nil {
			return nil, &fatalError{fmt.Sprintf(
				"Unexpected GitHub response on page %d: %s", page, head(body, 200))}
		}
		if _, ok := probe.([]any); !ok {
			return nil, &fatalError{fmt.Sprintf(
				"Unexpected GitHub response on page %d: %s", page, head(body, 200))}
		}

		var batch []Repo
		if err := json.Unmarshal(body, &batch); err != nil {
			return nil, &fatalError{fmt.Sprintf(
				"Unexpected GitHub response on page %d: %s", page, head(body, 200))}
		}
		if len(batch) == 0 {
			return all, nil
		}
		all = append(all, batch...)
	}
	warnf("Hit MAX_PAGES=%d; star list may be truncated.", g.cfg.MaxPages)
	return all, nil
}

// RepoStatus returns the HTTP status for a single repo. Never fatal: 404 is the
// answer we are looking for, not an error. This is how a deleted repo is
// distinguished from one the user merely un-starred.
func (g *GitHub) RepoStatus(ctx context.Context, fullName string) int {
	req, err := g.newRequest(ctx, g.apiBase+"/repos/"+fullName)
	if err != nil {
		return 0
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func head(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n])
	}
	return string(b)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
