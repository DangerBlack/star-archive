# GitHub Star Archive → S3

> *"It's on GitHub" is a hosting arrangement, not a preservation strategy.*

On **23 July 2026**, India's Cyber Crime Coordination Centre — part of the
Ministry of Home Affairs — ordered GitHub to remove three **BitChat**
repositories under Section 79(3)(b) of the IT Act, reportedly giving it **three
hours** to comply. The stated basis was not any specific infringing file. It was
that Bluetooth mesh messaging keeps working during a government-imposed internet
shutdown. **Briar** and **Bridgefy** were targeted in parallel at the app stores.

Whether GitHub actually complied is, as of this writing, **disputed**. TechCrunch
found the repositories still reachable from India and no matching entry in
GitHub's public takedown log; other outlets reported removal, and notices sent to
people who had forked the code.
([TechCrunch](https://techcrunch.com/2026/07/24/indias-move-against-jack-dorseys-bitchat-sparks-legal-debate/),
[CoinDesk](https://www.coindesk.com/tech/2026/07/24/india-orders-takedown-of-jack-dorsey-s-bitcoin-linked-messaging-app-bitchat),
[MediaNama on the wider sweep](https://www.medianama.com/2026/07/223-government-targets-bitchat-briar-bridgefy/))

Which is rather the point. Nobody outside those rooms can currently tell you
whether that code will be there tomorrow. It depends on a company's lawyers, a
ministry's patience, and a three-hour clock — none of which you control, and none
of which will consult you.

So that star you added because the code was interesting? It persists at the
pleasure of a hosting company, its owner's continued interest, and whichever
ministry filed the most recent notice. None of those three promised you anything.

This tool assumes all three will eventually let you down.

It archives **every repository you've starred** to any S3-compatible bucket as
**one `git bundle` per repo** — a real, clone-able git artifact, not a tarball of
someone's opinion about what mattered.

The threat model is specifically **a repo disappearing from GitHub**: deleted by
its owner, DMCA'd, taken down by government order, made private, or the account
banned. It is *not* primarily about protecting you from your own data loss —
which is why it will never delete anything, and why it tells you loudly when
something you archived has stopped existing upstream.

That framing drives every design decision below.

## Core guarantees

- **Nothing is ever deleted from S3.** Not un-starred repos, not anything. A
  repo deleted from GitHub also silently vanishes from your starred list, so any
  "prune what's no longer starred" behaviour would destroy the last copy of
  precisely the thing you were protecting. `DELETE_REMOVED=true` is explicitly
  refused with a warning.
- **One S3 object per repo.** A `.git` directory is thousands of tiny files,
  which S3 handles poorly and expensively. A bundle is a single blob.
- **Unchanged repos cost nothing.** `git ls-remote` detects change without
  needing any local objects, so dormant repos are skipped entirely — no clone,
  no upload, no new object version.
- **Every bundle is verified before upload** with `git bundle verify`. An
  unverifiable bundle is never uploaded and the repo is reported as failed.
- **Deletion is detected and reported.** Repos that leave your star list are
  probed: `404` means gone from GitHub (your bundle is now the only copy, logged
  loudly and tombstoned in the catalog); `200` means you merely un-starred it.
  These look identical in the star list but mean completely different things.

## How it works

Each run:

1. Fetch the full starred list (`GET /user/starred`, paginated).
2. `git ls-remote` each repo and hash the advertised refs. Same as last run →
   **skip**.
3. Changed or new → update/create a local mirror → `git bundle create --all` →
   `git bundle verify` → upload the bundle and its metadata.
4. Diff the star list against what's known, and classify anything that vanished.
5. Write a catalog manifest.

## S3 layout

```
<prefix>/bundles/<owner>/<repo>.bundle   # the archive, directly git clone-able
<prefix>/meta/<owner>/<repo>.json        # description, topics, language, license,
                                         #   stars, ref digest, backed_up_at, status
<prefix>/lfs/<owner>/<repo>/...          # only when MIRROR_LFS=true
<prefix>/manifest.json                   # catalog of everything held
```

Keys are **stable** — the same repo always writes the same key. History comes
from **bucket versioning**, which you should enable (see below).

The metadata matters more than it looks: when a repo is deleted, its
description, topics and README context die with it. A bundle alone won't tell
you what `randomuser/tool` even was.

## Restoring

Fetch the bundle with any S3 client, then clone it:

```bash
aws s3 cp s3://$S3_BUCKET/github-stars/bundles/owner/repo.bundle . \
  --endpoint-url $S3_ENDPOINT_URL      # or rclone, mc, the Cubbit console...
git clone repo.bundle repo
```

That's it — a bundle is a first-class git remote. All branches and tags come
back. Verified in the test suite, including for a repo that had been "deleted".

## Setup

Docker is the intended deployment:

```bash
git clone https://github.com/DangerBlack/star-archive
cd star-archive
cp .env.example .env      # edit: token, bucket, S3 endpoint + creds
docker compose up -d --build
docker compose logs -f
```

Or build the binary directly — it needs `git` on PATH and nothing else:

```bash
go install github.com/DangerBlack/star-archive/cmd/star-archive@latest
```

Estimate first — this really is a no-op:

```bash
DRY_RUN=true RUN_ONCE=true docker compose run --rm star-backup
```

## Bucket configuration

**Enable versioning.** With stable keys, versioning *is* your history: each
change to a repo creates a new version of its bundle.

**Add a lifecycle policy.** A ready-made one is in
[`examples/lifecycle.json`](examples/lifecycle.json):

```bash
aws s3api put-bucket-lifecycle-configuration --bucket "$S3_BUCKET" \
  --endpoint-url "$S3_ENDPOINT_URL" \
  --lifecycle-configuration file://examples/lifecycle.json
```

It does three things:

1. **Aborts incomplete multipart uploads after 7 days.** Large bundles are
   uploaded multipart, and an interrupted run leaves orphaned parts that are
   billed but do not show up in an ordinary object listing. This is the rule
   people forget, and the one most likely to cost you money quietly.
2. **Expires noncurrent bundle versions** after 90 days, keeping at least the 3
   most recent. Each change writes a *whole* new bundle, not a delta, so without
   this the bucket grows by the size of every changed repo every week, forever.
3. **Expires noncurrent metadata versions** after 30 days — metadata churns more
   (star counts move) and matters less.

> **Never add an `Expiration` rule on current versions.** That deletes the
> archive itself. A rule like "expire objects after 365 days" would destroy
> exactly what this tool exists to preserve. Only ever expire
> `NoncurrentVersion*` and incomplete uploads.

A repo deleted from GitHub stops receiving new versions, so its last good bundle
stays *current* and is never touched by these rules. That is deliberate: the
archive of a vanished repo must not age out.

**If you also enable Object Lock**, keep its retention period **shorter than**
the noncurrent expiry above, or lifecycle deletions will fail against locked
versions and the rules will silently stop reclaiming space.

**Object Lock (WORM) is a good fit and fully supported here**, because this tool
only ever writes — it never deletes. Combined with a bucket default retention,
the credentials inside the container cannot destroy your archive even if they
leak. Requires versioning, must be enabled at bucket creation, and provider
support varies; verify with yours.

**Withhold `s3:DeleteObject`** from the credentials entirely. The tool doesn't
need it.

## Configuration

All configuration is generic `S3_*` — nothing is AWS-specific. The binary speaks
S3 natively (via the AWS SDK) and can be pointed at any endpoint; there is no
`aws` CLI in the image.

### Required

| Variable       | Meaning                                              |
|----------------|------------------------------------------------------|
| `GITHUB_TOKEN` | PAT. Prefer a **fine-grained, read-only** token       |
| `S3_BUCKET`    | Target bucket name (no `s3://`)                       |

### S3 target

| Variable               | Default        | Meaning                                          |
|------------------------|----------------|--------------------------------------------------|
| `S3_ENDPOINT_URL`      | *(empty)*      | Custom endpoint; empty = real AWS S3              |
| `S3_REGION`            | `us-east-1`    | Region (`auto` for Cloudflare R2)                 |
| `S3_ACCESS_KEY_ID`     | *(empty)*      | Empty = use instance/IRSA/container role          |
| `S3_SECRET_ACCESS_KEY` | *(empty)*      | —                                                 |
| `S3_SESSION_TOKEN`     | *(empty)*      | Temporary/STS credentials only                    |
| `S3_FORCE_PATH_STYLE`  | `auto`         | `auto` = path-style when an endpoint is set       |
| `S3_PREFIX`            | `github-stars` | Key prefix inside the bucket                      |
| `S3_PART_SIZE_MB`      | `64`           | Multipart part size; 5 is the minimum S3 allows    |
| `S3_UPLOAD_CONCURRENCY`| `4`            | Parallel parts per upload                          |

Large bundles are uploaded **multipart** automatically. A single-shot `PutObject`
is capped at 5 GiB on AWS and often far lower on S3-compatible providers, which
shows up as `EntityTooLarge`; the part size also sets the object-size ceiling,
since S3 permits at most 10,000 parts (64 MiB parts → 640 GiB).

### Schedule and behavior

| Variable            | Default | Meaning                                              |
|---------------------|---------|------------------------------------------------------|
| `INTERVAL_HOURS`    | `168`   | Weekly. The risk is disappearance, not staleness      |
| `RUN_ONCE`          | `false` | `true` = single run then exit (cron / CronJob)         |
| `DRY_RUN`           | `false` | `true` = no clones, no uploads; report only           |
| `JOBS`              | `4`     | Parallel workers                                      |
| `QUIET`             | `false` | `true` = suppress per-repo progress lines             |
| `MAX_RETRIES`       | `4`     | Attempts per git / S3 operation, exponential backoff  |
| `LSREMOTE_TIMEOUT`  | `120`   | Seconds per change-detection probe                    |
| `GIT_TIMEOUT`       | `3600`  | Seconds before a clone/update is killed               |
| `HTTP_TIMEOUT`      | `60`    | Seconds per GitHub API call                           |
| `MAX_RATE_WAITS`    | `6`     | Consecutive rate-limit waits before abandoning        |
| `MAX_PAGES`         | `200`   | Pagination safety cap (20k repos)                     |
| `DEST`              | `/data/repos` | Local mirrors (the working set)                 |
| `WORK_DIR`          | `/data/work`  | Scratch space for bundles                       |
| `STATE_DIR`         | `/data/state` | Run metadata and the local catalog              |
| `MIN_FREE_MB`       | `2048`  | Refuse to start below this free space; 0 = no guard    |
| `DELETE_REMOVED`    | —       | **Refused.** Kept only to warn if you set it          |

### Repo selection

| Variable           | Default   | Meaning                                          |
|--------------------|-----------|--------------------------------------------------|
| `INCLUDE_REPOS`    | *(empty)* | Allowlist of globs; empty = all                   |
| `EXCLUDE_REPOS`    | *(empty)* | Denylist, applied after the allowlist             |
| `MAX_REPO_SIZE_MB` | `0`       | Skip repos bigger than this; 0 = no limit         |

Comma- or space-separated globs, matched **case-insensitively** on `owner/repo`:

```bash
EXCLUDE_REPOS=torvalds/*, */*-docs, someorg/hugerepo
INCLUDE_REPOS=myorg/*
MAX_REPO_SIZE_MB=500
```

If your filters select *nothing*, the run fails rather than proceeding.

### Git LFS

| Variable                | Default | Meaning                                  |
|-------------------------|---------|------------------------------------------|
| `MIRROR_LFS`            | `false` | Also archive LFS objects                  |
| `LFS_RETRY_AFTER_HOURS` | `168`   | Cooldown after an LFS failure             |
| `LFS_TIMEOUT`           | `900`   | Seconds per LFS fetch                     |

**A git bundle contains git objects only — never LFS objects.** With
`MIRROR_LFS=true`, LFS payloads are uploaded separately under `lfs/`. Note this
reintroduces many small objects, since LFS storage is one content-addressed file
per blob; that's inherent to LFS, not a choice made here.

Off by default because **LFS bandwidth is metered against the account that owns
the repository**, not yours. Mirroring third-party LFS repos spends other
people's quota and gets throttled. If a repo's owner has exhausted their budget
you will see `exceeded its LFS budget` — that is unfixable from your side, so
such repos go on a cooldown instead of being retried every run.

An LFS failure is reported separately (`lfs_fail=`) rather than as a repo
failure, because the git history *was* archived successfully.

### Health monitoring

| Variable              | Default        | Meaning                              |
|-----------------------|----------------|--------------------------------------|
| `HEALTHCHECK_URL`     | *(empty)*      | Ping URL; empty = disabled            |
| `HEALTHCHECK_STYLE`   | `healthchecks` | `healthchecks` or `simple`             |
| `HEALTHCHECK_TIMEOUT` | `10`           | Seconds before a ping is abandoned     |

`healthchecks` style sends `$URL/start`, then `$URL` on success or `$URL/fail`
on failure, with a counter summary as the body. `simple` sends only the success
ping (for Uptime Kuma push, where silence is the down signal).

A monitoring failure never fails a backup. Fatal errors ping `/fail` before
exiting. The URL is treated as a secret and never logged.

## Monitoring output

`$STATE_DIR/last_run` after a successful run:

```
archived=12 unchanged=394 fail=0 lfs_fail=0 filtered=2 invalid=0 \
  deleted_from_github=1 duration_s=284 disk_kb=19874312
```

`deleted_from_github` is the number that matters. `$STATE_DIR/gone_repos` is an
append-only log of every repo that has ever disappeared, with a timestamp.

## Reliability behavior

- Transient failures retry with exponential backoff.
- GitHub rate limits honored via `Retry-After` / `x-ratelimit-reset`, bounded by
  `MAX_RATE_WAITS` so a throttled run can't hang.
- Failed clones are cleaned up, so a partial directory is never mistaken for a
  valid mirror.
- The ref digest is written **only after a successful upload**, so a failed
  upload is retried next run instead of being considered current.
- One bad repo never aborts the run.
- An empty star list does nothing rather than something destructive.
- If the worker pool returns fewer results than repos dispatched, the run
  refuses to record success.
- `SIGTERM` shuts down promptly, including mid-sleep.

## Security

- The GitHub token reaches git via an in-memory credential helper scoped to
  `github.com`, answering only `get`. It's never written to disk, never enters
  `/data` or S3, and is redacted from logged git errors.
- Repo names are validated against `owner/repo` before use as paths or S3 keys;
  clone URLs must be on `github.com`.
- The container runs `read_only`, `cap_drop: ALL`, `no-new-privileges`.
- Credentials are optional — omit them to use a role.

The container runs as **uid 10001, fully read-only, `cap_drop: ALL`,
`no-new-privileges`**. Only `/data` is writable — git configuration is passed
per-invocation instead of being written to a global config, and metadata is
uploaded from memory, so no writable `HOME` or `/tmp` is required.

There is **no `aws-cli` and no Python** in the image: S3 is spoken natively by
the binary (43 MB total).

## Development

A single static Go binary. `git` is invoked as a subprocess deliberately: the
whole value of this tool is that bundles are produced by *real* git, not a
reimplementation that might disagree about what a backup contains.

```bash
make            # lint, spec, build
make build      # -> ./star-archive
make test       # the behavioral spec
make docker     # build the image
```

`test/run-tests.sh` is the arbiter of correctness — 65 black-box assertions
covering the deletion-detection path, multipart uploads and two full restore
drills. It only sets environment variables and inspects S3 keys, state files and
log output, so it constrains behavior rather than implementation.
`test/stubsrv` provides stub GitHub, S3 and health-ping endpoints, so the suite
exercises the real binary over real HTTP without touching the network.

## How this was built, and how much to trust it

**This is vibecoded.** It was designed and written in a single extended session
of AI pair-programming (Claude Opus 5), with a human directing the architecture
and calling the shots on every trade-off. That's a disclosure, not an apology —
but calibrate accordingly, and read the rest of this section before pointing it
at anything you care about.

What that means concretely, stated as plainly as possible:

**Tested.** 73 black-box assertions, green in CI, covering the deletion-detection
path, multipart uploads, hostile input, secret leakage, and **two full restore
drills** — including restoring a repo that had been "deleted" upstream. The suite
only sets environment variables and inspects S3 keys, state files and log output,
so it constrains behavior rather than implementation.

**Actually run.** One real deployment: 408 starred repos, ~37 GB, against Cubbit
DS3. Not a hypothetical.

**Bugs that only the live run found**, all now regression-tested:

| Bug | Why stubs missed it |
|---|---|
| `EntityTooLarge` on big bundles | test bundles were kilobytes; real providers cap single-shot PUT |
| Bind-mount ownership | named volumes inherit uid from the image, bind mounts don't |
| Stale `.bundle.lock` blocking repos forever | needed a killed run to produce one |

That table is the honest argument for and against this tool at once: the tests
are real and they still didn't catch everything, which is true of all tests.

**Not audited by anyone else. One user. No stable release.** If you are trusting
it with the only surviving copy of something, do the thing you should do with any
backup tool and **verify a restore yourself** before you need it:

```bash
aws s3 cp s3://$S3_BUCKET/github-stars/bundles/owner/repo.bundle . \
  --endpoint-url $S3_ENDPOINT_URL
git clone repo.bundle && cd repo && git log --oneline | head
```

## Known gaps

- `git clone --mirror` fetches every ref the remote advertises, which on GitHub
  may include `refs/pull/*`. If actual disk use greatly exceeds the `DRY_RUN`
  estimate, that is the first thing to check; a restricted refspec is the fix.
- Upstream **history rewrites are archived silently**. A force-push that destroys
  history produces a smaller bundle with no warning; your protection is bucket
  versioning plus the retention window you configure, not a notification.
- Secondary rate limits are handled only insofar as GitHub sends `Retry-After`.
- Base images are not pinned by digest, so `git` CVEs are patched only when you
  rebuild.

## License and affiliation

[MIT](LICENSE).

A **personal project** by [DangerBlack](https://github.com/DangerBlack). The
views in this README are the author's own and represent no employer. Nothing here
is endorsed by, or speaks for, any company.

Archiving other people's repositories does not change their licensing. A bundle
carries the upstream project's own license along with its history; this license
covers the archiver, not the archive.
