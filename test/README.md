# Test suite

`run-tests.sh` is the behavioral spec for this tool, and the arbiter of
correctness: if it fails, the change is wrong regardless of how it looks.

## Running

```bash
./run-tests.sh                              # builds and tests ../cmd/star-archive
BACKUP_CMD=/path/to/binary ./run-tests.sh   # test an explicit binary
KEEP=1 ./run-tests.sh                       # leave the temp dir for inspection
```

Requires `git`, `jq`, `sha256sum` and the go toolchain. Runs in a few seconds and
hits no network.

## Why it's black-box

The suite only sets environment variables, runs the binary, and inspects the
resulting S3 keys, state files and log output. It never calls internal functions.
That is deliberate: it constrains *behavior*, so it survives refactors and would
validate a reimplementation.

`BACKUP_CMD` is the only knob needed to point it at a different build. This is how
the Go port was validated — the same suite passed against the original bash
implementation before it was removed.

## How the stub server works

- **`stubsrv`** serves the three endpoints the tool talks to, on ephemeral ports:
  - *GitHub*: the paginated starred list, and the single-repo existence probe
    that distinguishes a deleted repo from an un-starred one.
  - *S3*: PutObject plus the full multipart dance (initiate / part / complete),
    materializing a directory tree so tests assert on exact keys. Any `DELETE`,
    or a POST carrying a bulk-delete payload, is recorded as
    `VIOLATION-DELETE` and answered 403 — the never-delete guarantee is enforced
    by the fixture, not merely asserted.
  - *Health pings*: logged with their bodies.
- Control files in the api dir (`_status`, `_hdrs`, `_pingfail`, `_deleted`) are
  read per request, so the suite can change server behavior between runs without
  restarting it.
- Real git repositories are created as local bare origins, and
  `url.<path>.insteadOf` rewrites `https://github.com/` to point at them. So
  clones, fetches, bundling and restores all exercise real git.

## What is asserted

| Group | Guarantee under test |
|---|---|
| First archive | one bundle per repo, metadata + manifest, no loose git files in S3 |
| Unchanged repos | skipped entirely; nothing re-uploaded |
| Changed repo | only that repo is re-archived |
| **Deleted from GitHub** | detected, reported, archive **retained**, metadata tombstoned |
| Un-starring | classified as *not* a deletion |
| Restore | `git clone` from the bundle recovers commits, tags and contents |
| Never delete | `DELETE_REMOVED=true` refused; no `rm`/`--delete` ever issued |
| Selection | include/exclude globs; selecting nothing aborts the run |
| Hostile input | path traversal, extra segments, off-GitHub URLs rejected |
| API failures | error objects, 401, 403-scope, bounded rate-limit waiting |
| Health pings | start/success/fail, monitor outage doesn't fail the run |
| Secrets | token and ping URL absent from logs, disk and S3 |
| Large bundles | multipart upload; reassembled object restores bit-exact |
| Dry run | genuinely changes nothing |

## Adding a case

Use `chk <name> <actual> <expected>`. Keep assertions black-box — if a test
needs to reach inside the implementation, the guarantee is probably stated at
the wrong level.
