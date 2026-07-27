# Test suite

`run-tests.sh` is the behavioral spec for this tool. It is the arbiter of
correctness across implementations.

## Running

```bash
./run-tests.sh                              # tests ../backup.sh
BACKUP_CMD="../star-archive" ./run-tests.sh # tests a compiled binary
KEEP=1 ./run-tests.sh                       # leave the temp dir for inspection
```

Requires `git`, `jq`, `sha256sum`. Runs in a few seconds, hits no network.

## Why it's black-box

The suite only sets environment variables, runs the tool, and inspects the
resulting S3 keys, state files and log output. It never sources the script or
calls internal functions. That is deliberate: it constrains *behavior*, so the
same suite validates a rewrite in another language.

`BACKUP_CMD` is the only knob needed to point it at a different implementation.

## How the mocks work

- **`mocks/curl`** stands in for every HTTP call: the paginated starred list,
  the single-repo existence probe (which is how repo deletion is detected), and
  health pings. `MOCK_STATUS` / `MOCK_HDRS` force error responses;
  `MOCK_DELETED` lists repos whose probe should return 404.
- **`mocks/aws`** materializes a local directory tree standing in for the
  bucket, so tests assert on exact S3 keys. It deliberately supports **only**
  `cp` and `sync` — if the tool ever issues an `rm` or `--delete`, the mock
  exits non-zero rather than quietly handling it.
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
| Dry run | genuinely changes nothing |

## Adding a case

Use `chk <name> <actual> <expected>`. Keep assertions black-box — if a test
needs to reach inside the implementation, the guarantee is probably stated at
the wrong level.
