# CLAUDE.md — GitHub Star Archive → S3

Context file for continuing this project in Claude Code. Source of truth for
what the project is, why it's built this way, and what's left.

## Goal and threat model

Keep **all** of the user's starred GitHub repositories archived to S3-compatible
storage (the user works at Cubbit; DS3 is the target), as **one `git bundle` per
repo**.

**The threat is a repo DISAPPEARING from GitHub** — deleted by its owner,
DMCA'd, made private, account banned. It is *not* primarily about the user
losing their own data. Every design decision below follows from that.

## Non-negotiables (do not re-litigate)

1. **Nothing is ever deleted from S3.** A repo deleted from GitHub also silently
   vanishes from `/user/starred`, so any "prune what's no longer starred" logic
   would destroy the last copy of exactly what we're protecting. `DELETE_REMOVED`
   is deliberately **refused** with a warning, kept only to catch anyone setting
   it.
2. **One S3 object per repo.** A `.git` tree is thousands of tiny files; S3
   handles that poorly and expensively. Measured: a mirror is ~20 objects and
   grows by ~13 loose objects/refs *per update*. A bundle is 1 object.
3. **`git ls-remote` for change detection.** It needs no local objects, so
   dormant repos cost nothing — no clone, no upload, no new object version.
4. **Verify before upload.** `git bundle verify` must pass or the bundle is not
   uploaded and the repo is reported failed. Needs `--git-dir`; it errors with
   "need a repository to verify a bundle" without one.
5. **Disappearance is classified, not ignored.** Repos leaving the star list get
   probed: `404`/`451` = gone from GitHub (loud log, tombstoned metadata,
   `gone_repos` log); `200` = merely un-starred. Identical in the star list,
   completely different meaning.
6. **Naming:** all user-facing config is generic `S3_*`. The `aws` CLI is the S3
   client; the script maps `S3_*` → the `AWS_*` vars it requires internally.
   Never put `AWS_*` in docs, `.env.example` or compose.

## Current state

**Go is the implementation.** `cmd/star-archive`, a single static binary, green on
the spec: 65/65.

The original bash version has been **deleted**. It was kept only long enough to
validate the port — both implementations passed the same suite — and was then
removed because it could not run in the shipped image at all (no bash, curl, jq
or aws-cli), so it was not a real fallback. Recover it with
`git show fd12e8d:backup.sh` if ever needed.

Verified beyond the unit level: the **shipped container** was run end to end
against stub endpoints — fresh archive, skip-unchanged, a simulated repo deletion
(bundle retained + tombstoned), and a restore producing byte-identical content.

Still never run against a live GitHub account + real bucket.

## File inventory

| File                    | Purpose                                                  |
|-------------------------|----------------------------------------------------------|
| `cmd/star-archive/`     | The implementation. See per-file roles below.             |
| `Dockerfile`            | Multi-stage: golang builder → alpine + git + git-lfs.     |
| `docker-compose.yml`    | Weekly loop, persistent `/data`, read-only + non-root.    |
| `Makefile`              | `build` / `test` / `lint` / `fmt` / `docker`.              |
| `.env.example`          | Template for token, bucket, S3 endpoint + creds.          |
| `README.md`             | User-facing docs.                                         |
| `test/run-tests.sh`     | **The behavioral spec.** Black-box, 65 assertions.        |
| `test/stubsrv/`         | Stub GitHub + S3 (incl. multipart) + ping endpoints.      |
| `.github/workflows/ci.yml` | gofmt, vet, spec, shellcheck, image build.             |

### Go file roles

| File            | Responsibility                                              |
|-----------------|-------------------------------------------------------------|
| `main.go`       | config load, run orchestration, worker pool, schedule loop   |
| `config.go`     | the env contract; every default lives here                   |
| `github.go`     | API client, pagination, rate limits, existence probe         |
| `archive.go`    | ls-remote digest, mirror, bundle, verify, LFS                |
| `s3.go`         | uploader; exposes only Put, no delete path exists            |
| `classify.go`   | validation, selection, **vanished-repo classification**      |
| `state.go`      | STATE_DIR layout, ref digests, manifest, counters            |
| `health.go`     | ping styles, `fatal()`                                       |
| `healthcheck.go`| `-healthcheck` probe for the container HEALTHCHECK           |
| `diskguard.go`  | free-space guard                                             |
| `gitauth.go`    | per-invocation git config (see gotcha below)                 |
| `logging.go`    | log format + secret redaction                                |

## S3 layout

```
<prefix>/bundles/<owner>/<repo>.bundle   # git clone-able directly
<prefix>/meta/<owner>/<repo>.json        # description, topics, language, license,
                                         #   stars, ref_digest, backed_up_at, status
<prefix>/lfs/<owner>/<repo>/...          # only when MIRROR_LFS=true
<prefix>/manifest.json                   # catalog of everything held
```

Keys are **stable**; history comes from **bucket versioning** (chosen over
timestamped keys). Metadata matters because a deleted repo's description and
topics die with it — a bundle alone doesn't say what `randomuser/tool` was.

## Flow

1. Map `S3_*` → `AWS_*`; write `addressing_style` (path-style when a custom
   endpoint is set) to a credential-free `/tmp/s3-client.conf`.
2. Git credential helper reads `$GITHUB_TOKEN` in-memory, scoped to `github.com`,
   answering only `get`. `--replace-all` so a persistent `HOME` doesn't break
   run 2.
3. `fetch_starred_json` paginates into one JSON array. Validates the response is
   an array **before** paginating — an error *object* also has a `length`, which
   is what made the original loop non-terminating.
4. One `jq` pass emits NUL-delimited `name/url/size/meta` tuples; the parent
   validates, filters, and stages per-repo metadata. **NUL-delimited because
   descriptions contain tabs, quotes and newlines.** The delimiters must be
   `\u0000` escapes in the jq program — a raw NUL byte in the program text is
   rejected by jq and was a real bug.
5. `xargs -P $JOBS bash "$0" --backup-one` (self re-invocation; `bash "$0"` not
   `"$0"`, so the exec bit isn't required). Workers always exit 0 and report
   `OK`/`SKIP`/`FAIL`/`LFSFAIL` on **stdout**; all logging goes to **stderr**
   because stdout is the result channel.
6. Worker: `ls-remote` → digest → compare → mirror → `pack-refs` → bundle →
   verify → upload bundle → upload metadata → LFS (optional) → **write the ref
   digest last**, only on success, so a failed upload retries next run.
7. Accounting: `ok+skip+fail+lfsfail` must equal repos dispatched or the run
   refuses to record success.
8. `detect_vanished` — the reason this tool exists.
9. `build_manifest`, upload, write `last_success`/`last_run`.
10. `do_run()` wraps `run_backup()` with health pings.
11. Interval-aligned loop (no drift) unless `RUN_ONCE=true`; prompt SIGTERM.

## Configuration

Required: `GITHUB_TOKEN`, `S3_BUCKET`.
S3: `S3_ENDPOINT_URL`, `S3_REGION` (`us-east-1`), `S3_ACCESS_KEY_ID` /
`S3_SECRET_ACCESS_KEY` / `S3_SESSION_TOKEN` (all empty = instance/IRSA/container
role), `S3_FORCE_PATH_STYLE` (`auto`), `S3_PREFIX` (`github-stars`).
Schedule: `INTERVAL_HOURS` (**168**, weekly), `RUN_ONCE`, `DRY_RUN`, `JOBS` (4),
`QUIET`.
Timeouts/retries: `MAX_RETRIES` (4), `LSREMOTE_TIMEOUT` (120), `GIT_TIMEOUT`
(3600), `LFS_TIMEOUT` (900), `HTTP_TIMEOUT` (60), `MAX_RATE_WAITS` (6),
`MAX_PAGES` (200).
Paths: `DEST` (`/data/repos`), `WORK_DIR` (`/data/work`), `STATE_DIR`
(`/data/state`).
Selection: `INCLUDE_REPOS`, `EXCLUDE_REPOS`, `MAX_REPO_SIZE_MB` (0).
LFS: `MIRROR_LFS` (false), `LFS_RETRY_AFTER_HOURS` (168).
Health: `HEALTHCHECK_URL`, `HEALTHCHECK_STYLE` (`healthchecks`),
`HEALTHCHECK_TIMEOUT` (10).
**Refused:** `DELETE_REMOVED`.

## docker-compose: never hardcode env literals

Hardcoding `DRY_RUN: "false"` silently overrode `.env` and the shell, so the
README's own `DRY_RUN=true docker compose run` command performed a **full real
backup of 408 repos**. Every value must be `${VAR:-default}`. Also note
`docker compose run` only passes variables that appear in the `environment:`
block — `RUN_ONCE` was missing entirely and defaulted to false.

## Git LFS

A bundle contains git objects only — **never LFS objects**. With `MIRROR_LFS=true`
they're uploaded separately under `lfs/`, which reintroduces many small objects
(inherent to LFS's content-addressed storage, not a choice here).

Opt-in and should stay opt-in: **LFS bandwidth is metered against the repo
owner's account**, so mirroring third-party LFS repos spends other people's
quota. Confirmed live: `utkarshdalal/GameNative` returns "exceeded its LFS
budget" — unfixable from our side, hence `LFS_RETRY_AFTER_HOURS` cooldown rather
than failing forever every run. An LFS failure reports `LFSFAIL`, counted
separately from `fail`, because the git history *was* archived.

## Health pings

Optional dead-man's switch; catches the one thing the container `HEALTHCHECK`
cannot — the job never running. Styles: `healthchecks` (`/start`, bare, `/fail`)
and `simple` (success only; silence = down). Verified against the healthchecks.io
docs: `/start`, `/fail`, `/log` and `/{exit-status}` are all real, bodies up to
100 kB are stored.

Invariants: `hc_ping` always returns 0; `die()` pings `/fail` before exiting;
exactly one terminal ping per run (`die()` exits before `do_run()` can ping —
don't "fix" that by adding a ping in `run_backup`); the URL is a secret and is
never logged; bodies carry counters only, never git output.

## Why Go (done)

Bash was retired at ~690 lines with 10 `jq` calls. Five real bugs in this project
traced directly to its untyped-text model: progress lines corrupting the repo
list, logs written into the data file, results recovered with `grep -c '^OK'`,
raw NUL bytes in a jq program, and `local a=... b="$a"` evaluating empty. None of
those are expressible in Go — a worker returns a typed `Status`, JSON is a
struct, logging goes to a logger.

User explicitly rejected Python (dependency management, startup cost, breakage).

Decisions to preserve:
- **Shell out to `git`; never `go-git`.** The value of this tool is that bundles
  are real git artifacts. A reimplementation must not decide what backups
  contain.
- **`aws-sdk-go-v2` for S3, no `aws` CLI.** That also removes Python from the
  image entirely. `Uploader` exposes only `Put*` — there is no delete method to
  call by accident.
- **The spec is implementation-agnostic and must stay that way.** It only sets
  env vars and inspects S3 keys, state files and log output. Log phrases it greps
  for are part of the contract; changing wording breaks it deliberately.
- `GITHUB_API_BASE` exists so the suite can point at a stub. It is not
  documented for users.

## Hard-won gotchas — read before touching

- **`safe.directory` cannot be set via `-c` or `GIT_CONFIG_*`.** Git ignores it
  from those sources on purpose (honoring it would defeat the ownership check).
  It must be in a config *file*, so the Dockerfile runs
  `git config --system --add safe.directory '*'` at build time as root. Without
  this, mirrors on a volume owned by another uid fail with "dubious ownership".
- **Everything else is passed per-invocation** (`gitConfigArgs()`), not written
  to a global config. That is what allows `read_only: true` with no writable
  `HOME`. Do not "simplify" it back to `git config --global`.
- **`git bundle verify` needs `--git-dir`.** Without it: "need a repository to
  verify a bundle" — and since verification failure blocks upload, this silently
  archived nothing until fixed.
- **Never hardcode env literals in `docker-compose.yml`.** A literal
  `DRY_RUN: "false"` overrode `.env` and the shell, so the README's own dry-run
  command performed a full real backup of 408 repos. Everything must be
  `${VAR:-default}`. Also, `docker compose run` only forwards variables that
  appear in the `environment:` block — `RUN_ONCE` was missing entirely.
- **Binding a stub to `0.0.0.0` makes `Addr()` report `[::]`**, which is not a
  usable URL host; `stubsrv` therefore has a separate `-advertise` flag.
- **Bundle uploads must go through the transfer manager, never bare
  `PutObject`.** Single-shot PUT is capped at 5 GiB on AWS and much lower on some
  S3-compatible providers; `aquasecurity/trivy` hit `EntityTooLarge` on Cubbit.
  `S3_PART_SIZE_MB` also bounds max object size (10,000 parts max).
  `feature/s3/manager` is marked deprecated for `transfermanager`, but the latter
  is still v0.x — stay on the stable v1 until it ships v1.
- **Bind mounts do NOT inherit ownership from the image** (named volumes do). A
  host `/data` owned by root fails for uid 10001; either `chown -R 10001:10001`
  it or run the container with `user:` set to the host owner (possible because no
  writable HOME is needed).
- Private starred repos need `repo` scope on a classic token; a **fine-grained
  read-only** token is strongly preferred (a backup tool should never hold push
  rights).
- `.size` from the API excludes LFS, so dry-run estimates understate LFS repos.
- `git clone --mirror` fetches every advertised ref, which on GitHub may include
  `refs/pull/*`. Unverified against a live repo; if actual disk >> estimate,
  that's the first thing to check, and a restricted refspec is the fix.
- Secondary rate limits handled only insofar as GitHub sends `Retry-After`.
- **The test suite MUST set `GIT_CONFIG_GLOBAL`, not just `HOME`.** It writes a
  `url.insteadOf` rewrite for `https://github.com/` so clones hit local origins.
  Leaking that into a real global config silently redirects every github.com
  clone and push on the machine to a temp directory — this happened during
  development. `HOME` alone is insufficient because git can resolve the global
  config via XDG paths.
- **`WORK_DIR` is wiped wholesale at the start of each run, not by suffix.** A run
  killed mid-bundle leaves git's `<name>.bundle.lock`, which does not match
  `*.bundle`; git then refuses to bundle that repo on every later run
  ("Unable to create ... .lock: File exists"), blocking it permanently. Don't
  narrow that cleanup back to a glob.
- **The ref digest hashes SORTED `ls-remote` output.** Git does not guarantee
  advertisement order; hashing raw output risks a new digest for an unchanged
  repo, which would re-bundle and re-upload everything every run. Change
  detection compares against both the canonical and the legacy raw digest, so a
  format change never forces a full re-archive — keep that fallback if you ever
  touch the digest again.
- **`JOBS` (4) governs one phase, deliberately.** Splitting probe concurrency
  from archive concurrency was considered and rejected: at 408 repos the
  `ls-remote` sweep costs ~100s at JOBS=4, which is noise on a weekly schedule
  and not worth a second knob plus a phase boundary. Raise `JOBS` if the box can
  take it; don't reintroduce `PROBE_JOBS`.
- `aws-cli` version comes from Alpine's package; unpinned.
- `-healthcheck` derives its staleness threshold from `INTERVAL_HOURS` (2x), so
  it no longer disagrees with the schedule the way the old fixed 48h did.

## Backlog

1. **Run it for real** — live GitHub account + Cubbit bucket. Everything to date
   is against stubs. Enable bucket versioning first.
2. **Verify the `refs/pull/*` hypothesis** on the live run: compare `du -sk` of
   `DEST` against the `DRY_RUN` estimate. If much larger, add a restricted
   refspec (heads + tags).
3. **Kubernetes CronJob manifest** (`RUN_ONCE=true` + schedule).
4. **Richer notifications** — Slack/email with per-repo failure detail;
   `HEALTHCHECK_URL` already covers up/down.
5. **Pin the base images** by digest and set a rebuild cadence (git CVEs are the
   main remote attack surface).
6. ~~Delete `legacy/`~~ — done.

## Conventions

- Boring, scheduled, idempotent. Never clever.
- No secrets on disk or in the archived tree.
- Any behavior change must be expressed as an assertion in `test/run-tests.sh`.
