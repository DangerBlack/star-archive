#!/usr/bin/env bash
#
# Behavioral spec for the GitHub star archiver.
#
# This suite is the arbiter of correctness. It is deliberately BLACK-BOX: it only
# sets environment variables, runs the tool, and inspects the resulting S3 keys,
# state files and log output. It constrains behavior, not implementation, so it
# stays valid across refactors and would validate a reimplementation.
#
# Usage:
#   ./run-tests.sh                          # builds and tests ./cmd/star-archive
#   BACKUP_CMD=/path/to/bin ./run-tests.sh  # test an explicit binary
#   KEEP=1 ./run-tests.sh                   # leave the temp dir for inspection
#
# Requires: git, jq and the go toolchain. Hits no network.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/.." && pwd)"
TMP="${TMPDIR:-/tmp}/star-archive-tests.$$"
STUB_PID=""

pass=0; fail=0; failed_names=()
chk() { # chk <name> <actual> <expected>
  if [ "$2" = "$3" ]; then
    printf '  \033[32mPASS\033[0m  %s\n' "$1"; pass=$((pass + 1))
  else
    printf '  \033[31mFAIL\033[0m  %s\n        got:  %s\n        want: %s\n' "$1" "$2" "$3"
    fail=$((fail + 1)); failed_names+=("$1")
  fi
}
group() { printf '\n\033[1m### %s\033[0m\n' "$*"; }

cleanup() {
  [ -n "$STUB_PID" ] && kill "$STUB_PID" 2>/dev/null
  [ -n "${KEEP:-}" ] || rm -rf "$TMP"
}
trap cleanup EXIT

# ---------------------------------------------------------------- fixtures ---
setup() {
  rm -rf "$TMP"; mkdir -p "$TMP"/{api,origins/acme,home,s3}
  echo '[]' > "$TMP/api/empty.json"
  echo '[]' > "$TMP/api/page2.json"

  ( cd "$ROOT" && go build -o "$TMP/star-archive" ./cmd/star-archive ) || exit 1
  ( cd "$ROOT" && go build -o "$TMP/stubsrv" ./test/stubsrv ) || exit 1
  BACKUP_CMD="${BACKUP_CMD:-$TMP/star-archive}"

  # Three real repos, each 3 commits and a tag, served as local bare origins.
  local r d i
  for r in alpha beta gamma; do
    d="$TMP/src/$r"; mkdir -p "$d"
    git init -q -b main "$d"
    ( cd "$d" && git config user.email t@t && git config user.name t
      for i in 1 2 3; do echo "$r$i" > "f$i"; git add .; git commit -qm "c$i"; done
      git tag v1 ) >/dev/null 2>&1
    git clone -q --bare "$d" "$TMP/origins/acme/$r.git"
    git --git-dir="$TMP/origins/acme/$r.git" symbolic-ref HEAD refs/heads/main
  done

  # Isolate git configuration. GIT_CONFIG_GLOBAL is explicit and absolute:
  # relying on HOME alone is not enough, because git may resolve the global
  # config via XDG paths instead. This suite writes a url.insteadOf rewrite for
  # https://github.com/, so leaking it into the real config would silently
  # redirect every github.com clone and push on the machine to a temp directory.
  export HOME="$TMP/home"
  export GIT_CONFIG_GLOBAL="$TMP/home/.gitconfig"
  : > "$GIT_CONFIG_GLOBAL"
  # Rewrite github.com clone URLs to the local origins.
  git config --global --replace-all url."$TMP/origins/".insteadOf "https://github.com/"

  export GITHUB_TOKEN="ghp_testtoken123" S3_BUCKET="mybucket" S3_PREFIX="github-stars"
  export S3_ACCESS_KEY_ID=AKIATEST S3_SECRET_ACCESS_KEY=secretkeytest
  export S3_REGION=us-east-1 S3_FORCE_PATH_STYLE=true
  export DEST="$TMP/data/repos" WORK_DIR="$TMP/data/work" STATE_DIR="$TMP/data/state"
  export RUN_ONCE=true JOBS=2
  export AWS_CALLS="$TMP/aws.log" PING_LOG="$TMP/pings.log"

  # Stub GitHub, S3 and health-ping endpoints, so the real binary is exercised
  # over real HTTP without touching the network.
  "$TMP/stubsrv" -env-file "$TMP/stub.env" -api-dir "$TMP/api" \
    -s3-root "$TMP/s3" -s3-log "$TMP/aws.log" -ping-log "$TMP/pings.log" &
  STUB_PID=$!
  for _ in $(seq 1 50); do [ -s "$TMP/stub.env" ] && break; sleep 0.1; done
  [ -s "$TMP/stub.env" ] || { echo "stub server failed to start"; exit 1; }
  # shellcheck disable=SC1090
  . "$TMP/stub.env"
  export GITHUB_API_BASE="$GH_BASE" S3_ENDPOINT_URL="$S3_BASE"
  PING_URL="$PING_BASE/uuid-secret"
}

# Write a starred-list page for the named repos. Descriptions contain an escaped
# tab and quotes on purpose: metadata must survive hostile content.
mk_stars() {
  local first=1 r
  { printf '['
    for r in "$@"; do
      [ $first -eq 0 ] && printf ','; first=0
      printf '{"full_name":"acme/%s","clone_url":"https://github.com/acme/%s.git",' "$r" "$r"
      printf '"size":%s,"description":"the %s tool\\ttabbed, \\"quoted\\"",' "${SIZE_KB:-100}" "$r"
      printf '"topics":["cli"],"language":"Go","stargazers_count":42,"forks_count":3,'
      printf '"default_branch":"main","fork":false,"archived":false,'
      printf '"created_at":"2020-01-01T00:00:00Z","updated_at":"2024-01-01T00:00:00Z",'
      printf '"pushed_at":"2024-01-02T00:00:00Z","homepage":null,'
      printf '"owner":{"login":"acme"},"license":{"spdx_id":"MIT"}}'
    done
    printf ']'; } > "$TMP/api/page1.json"
}

mark_deleted() { printf '%s\n' "$@" > "$TMP/api/_deleted"; }

# Build an origin whose bundle exceeds S3's 5 MiB minimum part size, so the
# transfer manager is forced down the multipart path. Content is random because
# git would otherwise compress it away.
mk_big_origin() {
  # Separate locals: on one line, $name would not yet be set when $d is built.
  local name="$1" mb="$2"
  local d="$TMP/src/$name"
  mkdir -p "$d"; git init -q -b main "$d"
  ( cd "$d" && git config user.email t@t && git config user.name t
    head -c "$(( mb * 1024 * 1024 ))" /dev/urandom > blob.bin
    git add . && git commit -qm "big" ) >/dev/null 2>&1
  git clone -q --bare "$d" "$TMP/origins/acme/$name.git"
  git --git-dir="$TMP/origins/acme/$name.git" symbolic-ref HEAD refs/heads/main
}

# run translates the MOCK_* knobs into control files (read per request by the
# stub server) so test bodies stay identical across implementations.
run() {
  if [ -n "${MOCK_STATUS:-}" ]; then echo "$MOCK_STATUS" > "$TMP/api/_status"
  else rm -f "$TMP/api/_status"; fi
  if [ -n "${MOCK_HDRS:-}" ]; then echo "$MOCK_HDRS" > "$TMP/api/_hdrs"
  else rm -f "$TMP/api/_hdrs"; fi
  if [ -n "${PING_FAIL:-}" ]; then : > "$TMP/api/_pingfail"
  else rm -f "$TMP/api/_pingfail"; fi
  $BACKUP_CMD 2>&1
}

bundles() { find "$TMP/s3/github-stars/bundles" -name '*.bundle' 2>/dev/null; }
state()   { cat "$TMP/data/state/last_run" 2>/dev/null; }
s3f()     { find "$TMP/s3" -type f 2>/dev/null; }

# =============================================================== the spec ====
setup
printf 'binary under test: \033[1m%s\033[0m\n' "$BACKUP_CMD"
mk_stars alpha beta gamma

group "First archive: one bundle per repo, plus metadata and manifest"
out=$(run); rc=$?
chk "run succeeds"                 "$rc" "0"
chk "3 bundles uploaded"           "$(bundles | wc -l)" "3"
chk "3 metadata objects uploaded"  "$(find "$TMP/s3/github-stars/meta" -name '*.json' 2>/dev/null | wc -l)" "3"
chk "manifest uploaded"            "$([ -f "$TMP/s3/github-stars/manifest.json" ] && echo yes)" "yes"
chk "no loose git files in S3"     "$(s3f | grep -c 'objects/\|refs/\|packed-refs')" "0"
chk "counters"                     "$(state | grep -o 'archived=3 unchanged=0 fail=0')" "archived=3 unchanged=0 fail=0"
chk "manifest lists all repos"     "$(jq -r .repo_count "$TMP/s3/github-stars/manifest.json")" "3"
chk "metadata: language"           "$(jq -r '.repos[0].language' "$TMP/s3/github-stars/manifest.json")" "Go"
chk "metadata: license"            "$(jq -r '.repos[0].license' "$TMP/s3/github-stars/manifest.json")" "MIT"
chk "metadata: tabs/quotes intact" "$(jq -r '.repos[0].description' "$TMP/s3/github-stars/manifest.json")" "$(printf 'the alpha tool\ttabbed, "quoted"')"
chk "status marked present"        "$(jq -r '.repos[0].status' "$TMP/s3/github-stars/manifest.json")" "present"

group "Unchanged repos are skipped entirely"
: > "$TMP/aws.log"
run >/dev/null
chk "no bundle re-uploaded"        "$(grep -c 'bundles/' "$TMP/aws.log")" "0"
chk "all reported unchanged"       "$(state | grep -o 'archived=0 unchanged=3')" "archived=0 unchanged=3"

group "Only the changed repo is re-archived"
( cd "$TMP/src/beta" && echo new > newfile && git add . && git commit -qm "new work" ) >/dev/null 2>&1
git -C "$TMP/src/beta" push -q "$TMP/origins/acme/beta.git" main
: > "$TMP/aws.log"
run >/dev/null
chk "exactly one bundle uploaded"  "$(grep -c 'bundles/' "$TMP/aws.log")" "1"
chk "and it was beta"              "$(grep 'bundles/' "$TMP/aws.log" | grep -c beta)" "1"
chk "counters"                     "$(state | grep -o 'archived=1 unchanged=2')" "archived=1 unchanged=2"

group "A repo DELETED from GitHub is detected and its archive retained"
mark_deleted "acme/gamma"
mk_stars alpha beta
out=$(run)
chk "reported as GONE"             "$(echo "$out" | grep -c 'is GONE from GitHub')" "1"
chk "deleted counter"              "$(state | grep -o 'deleted_from_github=1')" "deleted_from_github=1"
chk "bundle RETAINED"              "$([ -f "$TMP/s3/github-stars/bundles/acme/gamma.bundle" ] && echo yes)" "yes"
chk "metadata tombstoned"          "$(jq -r .status "$TMP/s3/github-stars/meta/acme/gamma.json")" "gone_from_github"
chk "recorded in gone_repos"       "$(grep -c 'acme/gamma' "$TMP/data/state/gone_repos")" "1"

group "Un-starring is NOT deletion"
: > "$TMP/api/_deleted"
mk_stars alpha
out=$(run)
chk "reported as still existing"   "$(echo "$out" | grep -c 'still exists on GitHub')" "1"
chk "not counted as deleted"       "$(state | grep -o 'deleted_from_github=0')" "deleted_from_github=0"
chk "bundle retained anyway"       "$([ -f "$TMP/s3/github-stars/bundles/acme/beta.bundle" ] && echo yes)" "yes"

group "Restore: rebuild a repo from its bundle alone"
rm -rf "$TMP/restore"
git clone -q "$TMP/s3/github-stars/bundles/acme/gamma.bundle" "$TMP/restore" 2>/dev/null
chk "clone from bundle works"      "$([ -d "$TMP/restore/.git" ] && echo yes)" "yes"
chk "all commits recovered"        "$(git -C "$TMP/restore" rev-list --count HEAD 2>/dev/null)" "3"
chk "tags recovered"               "$(git -C "$TMP/restore" tag | wc -l)" "1"
chk "file contents intact"         "$(cat "$TMP/restore/f3" 2>/dev/null)" "gamma3"

group "Nothing is ever deleted from S3"
out=$(DELETE_REMOVED=true run)
chk "DELETE_REMOVED refused"       "$(echo "$out" | grep -c 'DELETE_REMOVED=true is IGNORED')" "1"
chk "no delete reached the bucket" "$(grep -c 'VIOLATION-DELETE\|--delete' "$TMP/aws.log")" "0"

group "Selection filters"
mk_stars alpha beta gamma
out=$(EXCLUDE_REPOS="acme/beta" run)
chk "excluded repo reported"       "$(echo "$out" | grep -c 'excluded acme/beta')" "1"
chk "filtered counted separately"  "$(state | grep -o 'filtered=1')" "filtered=1"
out=$(INCLUDE_REPOS="nonexistent/*" DELETE_REMOVED=true run)
chk "selecting nothing aborts"     "$(echo "$out" | grep -c 'No repos selected')" "1"

group "Hostile input is rejected before touching the filesystem"
cat > "$TMP/api/page1.json" <<'JSON'
[{"full_name":"../../etc/passwd","clone_url":"https://github.com/x/y.git","size":1},
 {"full_name":"a/b/c","clone_url":"https://github.com/x/y.git","size":1},
 {"full_name":"evil/repo","clone_url":"https://attacker.example.com/x.git","size":1},
 {"full_name":"acme/alpha","clone_url":"https://github.com/acme/alpha.git","size":100}]
JSON
out=$(run)
chk "path traversal rejected"       "$(echo "$out" | grep -c 'unexpected name: \.\./\.\./etc/passwd')" "1"
chk "extra path segment rejected"   "$(echo "$out" | grep -c 'unexpected name: a/b/c')" "1"
chk "off-GitHub clone URL rejected" "$(echo "$out" | grep -c 'unexpected clone URL')" "1"
chk "no stray dirs created"         "$(find "$TMP/data/repos" -maxdepth 1 \( -name etc -o -name a \) 2>/dev/null | wc -l)" "0"

group "GitHub API failure handling"
mk_stars alpha
echo '{"message":"Bad credentials"}' > "$TMP/api/page1.json"
out=$(run)
chk "error object is fatal, not an infinite loop" "$(echo "$out" | grep -c 'Unexpected GitHub response')" "1"
mk_stars alpha
out=$(MOCK_STATUS=401 run)
chk "401 is fatal"                  "$(echo "$out" | grep -c 'GITHUB_TOKEN is invalid')" "1"
out=$(MOCK_STATUS=403 MOCK_HDRS="x-ratelimit-remaining: 4999" run)
chk "403 without rate limit is fatal" "$(echo "$out" | grep -c 'lacks the required scope')" "1"
out=$(MOCK_STATUS=403 MOCK_HDRS="retry-after: 1" MAX_RATE_WAITS=2 run)
chk "rate-limit waiting is bounded" "$(echo "$out" | grep -c 'Still rate limited after 2 waits')" "1"

group "Health pings"
mk_stars alpha
: > "$TMP/pings.log"
HEALTHCHECK_URL="$PING_URL" run >/dev/null
chk "start ping sent"               "$(grep -c '/start' "$TMP/pings.log")" "1"
chk "success ping carries counters" "$(grep -c 'body=\[archived=' "$TMP/pings.log")" "1"
chk "no fail ping on success"       "$(grep -c '/fail' "$TMP/pings.log")" "0"
: > "$TMP/pings.log"
HEALTHCHECK_URL="$PING_URL" MOCK_STATUS=401 run >/dev/null
chk "fail ping on fatal error"      "$(grep -c '/fail' "$TMP/pings.log")" "1"
: > "$TMP/pings.log"
out=$(PING_FAIL=1 HEALTHCHECK_URL="$PING_URL" run); rc=$?
chk "unreachable monitor does not fail the run" "$rc" "0"
chk "ping failure warned"           "$(echo "$out" | grep -c 'health ping failed')" "2"
: > "$TMP/pings.log"
HEALTHCHECK_URL="$PING_URL" HEALTHCHECK_STYLE=simple MOCK_STATUS=401 run >/dev/null
chk "simple style sends nothing on failure" "$(wc -l < "$TMP/pings.log")" "0"
out=$(HEALTHCHECK_STYLE=bogus run)
chk "invalid style refuses to start" "$(echo "$out" | grep -c "HEALTHCHECK_STYLE must be")" "1"

group "Secrets never leak"
mk_stars alpha
out=$(HEALTHCHECK_URL="${PING_URL%/*}/SECRETUUID" run)
chk "token absent from output"      "$(echo "$out" | grep -c ghp_testtoken123)" "0"
chk "ping URL absent from output"   "$(echo "$out" | grep -c SECRETUUID)" "0"
chk "token absent from disk"        "$(grep -rl ghp_testtoken123 "$TMP/data" "$HOME/.gitconfig" 2>/dev/null | wc -l)" "0"
chk "token absent from S3 objects"  "$(grep -rl ghp_testtoken123 "$TMP/s3" 2>/dev/null | wc -l)" "0"

group "Leftovers from a killed run do not block repos"
# Regression: a run killed mid-bundle leaves git's "<name>.bundle.lock" in
# WORK_DIR. It does not match "*.bundle", so a suffix-based cleanup missed it and
# git then refused to bundle that repo on every subsequent run.
mk_stars alpha
rm -rf "$TMP/data"; mkdir -p "$TMP/data/work"
: > "$TMP/data/work/acme__alpha.bundle.lock"          # stale lock
: > "$TMP/data/work/acme__alpha.bundle"               # stale partial bundle
out=$(run); rc=$?
chk "run succeeds despite stale lock" "$rc" "0"
chk "repo was archived, not failed"   "$(state | grep -o 'archived=1 fail=0' || state | grep -o 'archived=1')" "archived=1"
chk "leftovers were reported"         "$(echo "$out" | grep -c 'leftover file')" "1"
chk "work dir left clean"             "$(find "$TMP/data/work" -type f | wc -l)" "0"

group "A digest stored by an older version is honoured, not re-uploaded"
# The change detector now hashes SORTED ls-remote output, because advertisement
# order is not guaranteed. Older versions hashed the raw output. Accepting both
# is what stops a format change from forcing a full re-archive of every repo.
mk_stars alpha
rm -rf "$TMP/data"; run >/dev/null                      # establishes a digest
raw=$(git ls-remote "$TMP/origins/acme/alpha.git" | sha256sum | cut -d" " -f1)
printf '%s\n' "$raw" > "$TMP/data/state/refs/acme__alpha"   # simulate the old format
: > "$TMP/aws.log"
run >/dev/null
chk "old-format digest accepted"    "$(state | grep -o 'archived=0 unchanged=1')" "archived=0 unchanged=1"
chk "nothing re-uploaded"           "$(grep -c 'bundles/' "$TMP/aws.log")" "0"
chk "digest rewritten canonically"  "$([ "$(cat "$TMP/data/state/refs/acme__alpha")" != "$raw" ] && echo yes)" "yes"
# And a genuine change must still be detected after the migration.
( cd "$TMP/src/alpha" && echo more > extra && git add . && git commit -qm more ) >/dev/null 2>&1
git -C "$TMP/src/alpha" push -q "$TMP/origins/acme/alpha.git" main
run >/dev/null
chk "real change still detected"    "$(state | grep -o 'archived=1 unchanged=0')" "archived=1 unchanged=0"

group "Large bundles use multipart upload, not a single PutObject"
# Regression: uploading with PutObject alone fails on real providers with
# "EntityTooLarge" once a bundle passes their single-shot limit.
mk_big_origin big 7
mk_stars big
rm -rf "$TMP/data"; : > "$TMP/aws.log"
out=$(S3_PART_SIZE_MB=5 run); rc=$?
chk "run succeeds"                  "$rc" "0"
chk "large bundle reached S3"       "$([ -f "$TMP/s3/github-stars/bundles/acme/big.bundle" ] && echo yes)" "yes"
chk "counters"                      "$(state | grep -o 'archived=1')" "archived=1"
chk "multipart was initiated"       "$(grep -c 'mpu-init .*big.bundle' "$TMP/aws.log")" "1"
chk "more than one part uploaded"   "$([ "$(grep -c 'mpu-part' "$TMP/aws.log")" -ge 2 ] && echo yes)" "yes"
# The reassembled bundle must be byte-identical, or multipart ordering is wrong.
rm -rf "$TMP/bigrestore"
git clone -q "$TMP/s3/github-stars/bundles/acme/big.bundle" "$TMP/bigrestore" 2>/dev/null
chk "multipart bundle is intact"    "$([ -d "$TMP/bigrestore/.git" ] && echo yes)" "yes"
chk "large blob restored bit-exact" "$(sha256sum "$TMP/bigrestore/blob.bin" 2>/dev/null | cut -d" " -f1)" "$(sha256sum "$TMP/src/big/blob.bin" | cut -d" " -f1)"

group "Dry run changes nothing"
mk_stars alpha beta gamma
rm -rf "$TMP/data" "$TMP/s3"; : > "$TMP/aws.log"
out=$(DRY_RUN=true run); rc=$?
chk "dry run succeeds"              "$rc" "0"
chk "reports a size estimate"       "$(echo "$out" | grep -c 'DRY_RUN: 3 repos selected; GitHub reports')" "1"
chk "warns about local mirror size" "$(echo "$out" | grep -c 'DRY_RUN: local mirrors will use')" "1"
chk "no repos cloned"               "$(find "$TMP/data/repos" -maxdepth 2 -name '*.git' 2>/dev/null | wc -l)" "0"
chk "no bundles uploaded"           "$(grep -c 'bundles/' "$TMP/aws.log")" "0"

# ================================================================ summary ====
printf '\n'
if [ "$fail" -eq 0 ]; then
  printf '\033[32m===== %s passed, 0 failed =====\033[0m\n' "$pass"
else
  printf '\033[31m===== %s passed, %s failed =====\033[0m\n' "$pass" "$fail"
  printf 'failed: %s\n' "${failed_names[*]}"
fi
exit $(( fail > 0 ? 1 : 0 ))
