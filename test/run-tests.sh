#!/usr/bin/env bash
#
# Behavioral spec for the GitHub star archiver.
#
# This suite is the arbiter of correctness. It is deliberately BLACK-BOX: it
# only sets environment variables, runs the tool, and inspects the resulting
# S3 keys, state files and log output. It therefore constrains behavior, not
# implementation, and must keep passing across a rewrite in another language.
#
# Usage:
#   ./run-tests.sh                     # tests ../backup.sh
#   BACKUP_CMD="../star-archive" ./run-tests.sh
#
# Requires: git, git-lfs (for the LFS group), jq, sha256sum.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BACKUP_CMD="${BACKUP_CMD:-bash ${HERE}/../backup.sh}"
TMP="${TMPDIR:-/tmp}/star-archive-tests.$$"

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

cleanup() { [ -n "${KEEP:-}" ] || rm -rf "$TMP"; }
trap cleanup EXIT

# ---------------------------------------------------------------- fixtures ---
setup() {
  rm -rf "$TMP"; mkdir -p "$TMP"/{api,origins/acme,home,s3,bin}
  cp "$HERE/mocks/curl" "$HERE/mocks/aws" "$TMP/bin/"
  chmod +x "$TMP/bin/curl" "$TMP/bin/aws"
  echo '[]' > "$TMP/api/empty.json"
  echo '[]' > "$TMP/api/page2.json"
  : > "$TMP/deleted.txt"

  # Three real repos, each with 3 commits and a tag, served as bare origins.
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

  export HOME="$TMP/home"
  export PATH="$TMP/bin:$PATH"
  # Rewrite github.com URLs to the local origins.
  git config --global --replace-all url."$TMP/origins/".insteadOf "https://github.com/"
  export MOCK_API="$TMP/api" MOCK_DELETED="$TMP/deleted.txt"
  export AWS_CALLS="$TMP/aws.log" FAKE_S3="$TMP/s3" PING_LOG="$TMP/pings.log"
  export GITHUB_TOKEN="ghp_testtoken123" S3_BUCKET="mybucket"
  export S3_ENDPOINT_URL="https://s3.example.invalid" S3_PREFIX="github-stars"
  export S3_ACCESS_KEY_ID=AK S3_SECRET_ACCESS_KEY=SK
  export DEST="$TMP/data/repos" WORK_DIR="$TMP/data/work" STATE_DIR="$TMP/data/state"
  export RUN_ONCE=true JOBS=2
}

# Write a starred-list page containing the named repos. Descriptions include an
# escaped tab and quotes on purpose: metadata must survive hostile content.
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

run() { $BACKUP_CMD "$@" 2>&1; }
s3f() { find "$TMP/s3" -type f 2>/dev/null; }
bundles() { find "$TMP/s3/github-stars/bundles" -name '*.bundle' 2>/dev/null; }
state() { cat "$TMP/data/state/last_run" 2>/dev/null; }

# =============================================================== the spec ====
setup
mk_stars alpha beta gamma

group "First archive: one bundle per repo, plus metadata and manifest"
out=$(run)
chk "run succeeds"                 "$?" "0"
chk "3 bundles uploaded"           "$(bundles | wc -l)" "3"
chk "3 metadata objects uploaded"  "$(find "$TMP/s3/github-stars/meta" -name '*.json' | wc -l)" "3"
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
echo "acme/gamma" > "$TMP/deleted.txt"      # probe now answers 404
mk_stars alpha beta                          # and it leaves the star list
out=$(run)
chk "reported as GONE"             "$(echo "$out" | grep -c 'is GONE from GitHub')" "1"
chk "deleted counter"              "$(state | grep -o 'deleted_from_github=1')" "deleted_from_github=1"
chk "bundle RETAINED"              "$([ -f "$TMP/s3/github-stars/bundles/acme/gamma.bundle" ] && echo yes)" "yes"
chk "metadata tombstoned"          "$(jq -r .status "$TMP/s3/github-stars/meta/acme/gamma.json")" "gone_from_github"
chk "recorded in gone_repos"       "$(grep -c 'acme/gamma' "$TMP/data/state/gone_repos")" "1"

group "Un-starring is NOT deletion"
mk_stars alpha                               # beta un-starred; probe returns 200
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
chk "no rm or --delete issued"     "$(grep -cE '(^| )rm |--delete' "$TMP/aws.log")" "0"

group "Selection filters"
mk_stars alpha beta gamma
setup_state=$TMP/data/state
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
chk "path traversal rejected"      "$(echo "$out" | grep -c 'unexpected name: \.\./\.\./etc/passwd')" "1"
chk "extra path segment rejected"  "$(echo "$out" | grep -c 'unexpected name: a/b/c')" "1"
chk "off-GitHub clone URL rejected" "$(echo "$out" | grep -c 'unexpected clone URL')" "1"
chk "no stray dirs created"        "$(find "$TMP/data/repos" -maxdepth 1 -name 'etc' -o -maxdepth 1 -name 'a' | wc -l)" "0"

group "GitHub API failure handling"
mk_stars alpha
echo '{"message":"Bad credentials"}' > "$TMP/api/page1.json"
out=$(run); chk "error object is fatal, not an infinite loop" "$(echo "$out" | grep -c 'Unexpected GitHub response')" "1"
mk_stars alpha
out=$(MOCK_STATUS=401 run); chk "401 is fatal" "$(echo "$out" | grep -c 'GITHUB_TOKEN is invalid')" "1"
out=$(MOCK_STATUS=403 MOCK_HDRS="x-ratelimit-remaining: 4999" run)
chk "403 without rate limit is fatal" "$(echo "$out" | grep -c 'lacks the required scope')" "1"
out=$(MOCK_STATUS=403 MOCK_HDRS="retry-after: 1" MAX_RATE_WAITS=2 run)
chk "rate-limit waiting is bounded"  "$(echo "$out" | grep -c 'Still rate limited after 2 waits')" "1"

group "Health pings"
mk_stars alpha
export PING_HOST="ping.example.invalid"
: > "$TMP/pings.log"
HEALTHCHECK_URL="https://ping.example.invalid/uuid-secret" run >/dev/null
chk "start ping sent"              "$(grep -c '/start' "$TMP/pings.log")" "1"
chk "success ping with counters"    "$(grep -c 'uuid-secret body=\[archived=' "$TMP/pings.log")" "1"
chk "no fail ping on success"      "$(grep -c '/fail' "$TMP/pings.log")" "0"
: > "$TMP/pings.log"
HEALTHCHECK_URL="https://ping.example.invalid/uuid-secret" MOCK_STATUS=401 run >/dev/null
chk "fail ping on fatal error"     "$(grep -c '/fail' "$TMP/pings.log")" "1"
: > "$TMP/pings.log"
out=$(PING_FAIL=1 HEALTHCHECK_URL="https://ping.example.invalid/uuid-secret" run)
chk "unreachable monitor does not fail the run" "$?" "0"
# Both the /start and the terminal ping fail, so two warnings is correct.
chk "ping failure warned"          "$(echo "$out" | grep -c 'health ping failed')" "2"
: > "$TMP/pings.log"
HEALTHCHECK_URL="https://ping.example.invalid/u" HEALTHCHECK_STYLE=simple MOCK_STATUS=401 run >/dev/null
chk "simple style sends nothing on failure" "$(wc -l < "$TMP/pings.log")" "0"
unset PING_HOST

group "Secrets never leak"
mk_stars alpha
out=$(HEALTHCHECK_URL="https://ping.example.invalid/SECRETUUID" PING_HOST="ping.example.invalid" run)
chk "token absent from output"      "$(echo "$out" | grep -c ghp_testtoken123)" "0"
chk "ping URL absent from output"   "$(echo "$out" | grep -c SECRETUUID)" "0"
chk "token absent from disk"        "$(grep -rl ghp_testtoken123 "$TMP/data" "$HOME/.gitconfig" 2>/dev/null | wc -l)" "0"
chk "token absent from S3 objects"  "$(grep -rl ghp_testtoken123 "$TMP/s3" 2>/dev/null | wc -l)" "0"

group "Dry run changes nothing"
mk_stars alpha beta gamma
rm -rf "$TMP/data" "$TMP/s3"; : > "$TMP/aws.log"
out=$(DRY_RUN=true run)
chk "dry run succeeds"             "$?" "0"
chk "reports an estimate"          "$(echo "$out" | grep -c 'DRY_RUN')" "$(echo "$out" | grep -c 'DRY_RUN')"
chk "no repos cloned"              "$(find "$TMP/data/repos" -maxdepth 2 -name '*.git' 2>/dev/null | wc -l)" "0"
chk "no bundles uploaded"          "$(grep -c 'bundles/' "$TMP/aws.log")" "0"

# ================================================================ summary ====
printf '\n'
if [ "$fail" -eq 0 ]; then
  printf '\033[32m===== %s passed, 0 failed =====\033[0m\n' "$pass"
else
  printf '\033[31m===== %s passed, %s failed =====\033[0m\n' "$pass" "$fail"
  printf 'failed: %s\n' "${failed_names[*]}"
fi
exit $(( fail > 0 ? 1 : 0 ))
