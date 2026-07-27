#!/usr/bin/env bash
#
# Archive ALL of a user's starred GitHub repositories to S3-compatible storage
# as one `git bundle` per repo.
#
# Design goals, in priority order:
#   1. Survive a repo being DELETED from GitHub. Nothing is ever removed from S3.
#   2. One S3 object per repo, not a tree of thousands of tiny git files.
#   3. Skip repos that haven't changed, so dormant repos cost nothing.
#
# Each run:
#   1. Fetches the full list of starred repos (picks up newly-starred ones)
#   2. `git ls-remote` each one and compares refs to the last run; unchanged
#      repos are skipped entirely
#   3. Changed/new repos: mirror, `git bundle create --all`, verify, upload
#   4. Detects repos that vanished from the star list and determines whether
#      they were un-starred (still on GitHub) or DELETED (your bundle is now
#      the only copy)
#
set -euo pipefail

# ---- Required config -------------------------------------------------------
: "${GITHUB_TOKEN:?Set GITHUB_TOKEN (a GitHub PAT with 'repo' + read access)}"
: "${S3_BUCKET:?Set S3_BUCKET (e.g. my-backup-bucket)}"

# ---- Optional config -------------------------------------------------------
DEST="${DEST:-/data/repos}"                  # local mirrors (working set)
WORK_DIR="${WORK_DIR:-/data/work}"           # scratch space for bundles
STATE_DIR="${STATE_DIR:-/data/state}"        # run metadata; NOT uploaded as-is
S3_PREFIX="${S3_PREFIX:-github-stars}"       # key prefix inside the bucket
INTERVAL_HOURS="${INTERVAL_HOURS:-168}"      # weekly; the risk is disappearance,
                                             #   not staleness
RUN_ONCE="${RUN_ONCE:-false}"                # true = single run then exit
DRY_RUN="${DRY_RUN:-false}"                  # true = no clones, no uploads
JOBS="${JOBS:-4}"                            # parallel workers
QUIET="${QUIET:-false}"                      # true = suppress per-repo progress
HTTP_TIMEOUT="${HTTP_TIMEOUT:-60}"           # seconds per GitHub API call
LSREMOTE_TIMEOUT="${LSREMOTE_TIMEOUT:-120}"  # seconds per ls-remote probe
GIT_TIMEOUT="${GIT_TIMEOUT:-3600}"           # seconds per clone/update
LFS_TIMEOUT="${LFS_TIMEOUT:-900}"            # seconds per LFS fetch (see below)
MAX_RETRIES="${MAX_RETRIES:-4}"              # attempts for git and S3 operations
MAX_PAGES="${MAX_PAGES:-200}"                # pagination safety cap (20k repos)
MAX_RATE_WAITS="${MAX_RATE_WAITS:-6}"        # consecutive rate-limit waits

# ---- Repo selection --------------------------------------------------------
# Comma- or space-separated glob patterns matched case-insensitively against
# "owner/repo". INCLUDE_REPOS (if set) is an allowlist applied first;
# EXCLUDE_REPOS then removes from whatever remains.
INCLUDE_REPOS="${INCLUDE_REPOS:-}"
EXCLUDE_REPOS="${EXCLUDE_REPOS:-}"
MAX_REPO_SIZE_MB="${MAX_REPO_SIZE_MB:-0}"    # 0 = no limit

# ---- Git LFS ---------------------------------------------------------------
# A git bundle contains git objects only -- NOT LFS objects. With MIRROR_LFS
# enabled, LFS objects are uploaded separately under lfs/. Note this
# reintroduces many small objects, because LFS storage is content-addressed one
# file per blob; that is inherent to LFS, not a choice made here.
MIRROR_LFS="${MIRROR_LFS:-false}"
# A repo whose owner has exhausted their LFS budget fails forever and there is
# nothing we can do about it. Don't retry it every run.
LFS_RETRY_AFTER_HOURS="${LFS_RETRY_AFTER_HOURS:-168}"

# ---- Health ping (optional dead-man's switch) ------------------------------
HEALTHCHECK_URL="${HEALTHCHECK_URL:-}"
HEALTHCHECK_STYLE="${HEALTHCHECK_STYLE:-healthchecks}"
HEALTHCHECK_TIMEOUT="${HEALTHCHECK_TIMEOUT:-10}"

# ---- S3 config (generic; works with Cubbit, AWS, MinIO, R2, B2, ...) -------
# Your config is S3_*. The aws CLI only reads AWS_*, so we map them here.
S3_ENDPOINT_URL="${S3_ENDPOINT_URL:-}"                 # empty = real AWS S3
S3_REGION="${S3_REGION:-us-east-1}"
S3_FORCE_PATH_STYLE="${S3_FORCE_PATH_STYLE:-auto}"     # auto|true|false
S3_ACCESS_KEY_ID="${S3_ACCESS_KEY_ID:-}"
S3_SECRET_ACCESS_KEY="${S3_SECRET_ACCESS_KEY:-}"
S3_SESSION_TOKEN="${S3_SESSION_TOKEN:-}"

if [ -n "$S3_ACCESS_KEY_ID" ]; then
  export AWS_ACCESS_KEY_ID="$S3_ACCESS_KEY_ID"
  export AWS_SECRET_ACCESS_KEY="$S3_SECRET_ACCESS_KEY"
  [ -n "$S3_SESSION_TOKEN" ] && export AWS_SESSION_TOKEN="$S3_SESSION_TOKEN"
fi
export AWS_DEFAULT_REGION="$S3_REGION"

case "$S3_FORCE_PATH_STYLE" in
  auto) if [ -n "$S3_ENDPOINT_URL" ]; then addressing=path; else addressing=auto; fi ;;
  true) addressing=path ;;
  *)    addressing=auto ;;
esac
export AWS_CONFIG_FILE=/tmp/s3-client.conf
printf '[default]\ns3 =\n    addressing_style = %s\n' "$addressing" > "$AWS_CONFIG_FILE"

S3_ARGS=()
[ -n "$S3_ENDPOINT_URL" ] && S3_ARGS+=(--endpoint-url "$S3_ENDPOINT_URL")

log() { printf '[%s] %s\n' "$(date -Is)" "$*"; }
warn() { log "WARN: $*" >&2; }
# Per-repo progress. Must go to stderr: a worker's stdout is the result channel,
# so anything logged there would be parsed as a result line.
progress() { [ "$QUIET" = "true" ] || log "  $*" >&2; }
die() {
  log "FATAL: $*" >&2
  hc_ping fail "FATAL: $*"
  exit 1
}

# ---- Health ping -----------------------------------------------------------
# Never affects the outcome of the backup: a monitoring failure is not a backup
# failure, so this always returns 0.
HC_SUMMARY=""
hc_ping() {
  local event="$1" body="${2:-}"
  [ -z "$HEALTHCHECK_URL" ] && return 0
  local url="${HEALTHCHECK_URL%/}"
  case "$HEALTHCHECK_STYLE" in
    healthchecks) [ -n "$event" ] && url="${url}/${event}" ;;
    simple)       [ -n "$event" ] && return 0 ;;
    *) warn "unknown HEALTHCHECK_STYLE '${HEALTHCHECK_STYLE}'; skipping ping"; return 0 ;;
  esac
  local args=(-fsS -m "$HEALTHCHECK_TIMEOUT" --retry 2 -o /dev/null -A "github-star-backup")
  [ -n "$body" ] && args+=(--data-raw "$body")
  # The URL is a secret (it embeds the check UUID), so it is never logged.
  if curl "${args[@]}" "$url" 2>/dev/null; then
    log "health ping sent (${event:-success})"
  else
    warn "health ping failed (${event:-success}); the backup itself is unaffected"
  fi
  return 0
}

# ---- Auth: scope the token to github.com, never write it to disk -----------
setup_git_auth() {
  # SC2016 is deliberate: the single quotes keep ${GITHUB_TOKEN} unexpanded so
  # git resolves it from the environment on each call. Expanding it here would
  # write the literal token into the git config.
  # --replace-all, not a plain set: if HOME is persistent the key already exists
  # from the previous run and a plain set aborts the whole run.
  # shellcheck disable=SC2016
  git config --global --replace-all \
    'credential.https://github.com.helper' \
    '!f() { test "$1" = get && { echo "username=x-access-token"; echo "password=${GITHUB_TOKEN}"; }; }; f'
  git config --global --replace-all credential.https://github.com.useHttpPath false
  git config --global --get-all safe.directory 2>/dev/null | grep -qxF '*' \
    || git config --global --add safe.directory '*'
}

# ---- Validation ------------------------------------------------------------
# full_name goes straight into filesystem paths and S3 keys, so it must be
# exactly "owner/repo": no traversal, no absolute path, no extra segments.
valid_full_name() {
  local n="$1"
  [[ "$n" =~ ^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$ ]] || return 1
  case "$n" in *..*) return 1 ;; esac
  return 0
}

valid_clone_url() {
  case "$1" in https://github.com/*) return 0 ;; *) return 1 ;; esac
}

matches_any() {
  local name="$1" list="$2" pat rc=1 prev
  [ -z "$list" ] && return 1
  prev="$(shopt -p nocasematch)"
  shopt -s nocasematch
  for pat in ${list//,/ }; do
    [ -z "$pat" ] && continue
    # Unquoted $pat is deliberate -- it must be a glob, not a literal.
    # shellcheck disable=SC2053
    if [[ "$name" == $pat ]]; then rc=0; break; fi
  done
  eval "$prev"
  return "$rc"
}

human_kb() {
  awk -v kb="${1:-0}" 'BEGIN{
    if (kb >= 1048576) printf "%.1f GB", kb/1048576;
    else if (kb >= 1024) printf "%.0f MB", kb/1024;
    else printf "%d KB", kb;
  }'
}

# ---- S3 helpers ------------------------------------------------------------
# Upload one file to one key, with retries. Never deletes anything.
s3_put() {
  local src="$1" key="$2" attempt=1 delay=5
  if [ "$DRY_RUN" = "true" ]; then
    progress "DRY_RUN: would upload $(basename "$src") -> s3://${S3_BUCKET}/${key}"
    return 0
  fi
  while :; do
    if aws "${S3_ARGS[@]}" s3 cp --only-show-errors "$src" "s3://${S3_BUCKET}/${key}" 2>&1; then
      return 0
    fi
    [ "$attempt" -ge "$MAX_RETRIES" ] && return 1
    attempt=$((attempt + 1)); sleep "$delay"; delay=$((delay * 2))
  done
}

# ---- Worker: back up one repo ----------------------------------------------
# Always exits 0 and reports OK / SKIP / FAIL on stdout so xargs never aborts
# the pool. Everything else goes to stderr.
backup_one() {
  local full_name="$1" clone_url="$2"
  local target="${DEST}/${full_name}.git"
  local safe="${full_name//\//__}"
  local bundle="${WORK_DIR}/${safe}.bundle"
  local refstate="${STATE_DIR}/refs/${safe}"
  local metafile="${STATE_DIR}/meta/${safe}.json"
  local errlog digest prev attempt=1 delay=5 rc

  errlog="$(mktemp)"
  # shellcheck disable=SC2064
  trap "rm -f '$errlog' '$bundle'" RETURN

  # --- 1. Cheap change detection: ls-remote needs no local objects ---
  if ! timeout -k 10 "$LSREMOTE_TIMEOUT" \
        git ls-remote "$clone_url" >"$errlog" 2>"${errlog}.err"; then
    warn "${full_name}: ls-remote failed"
    sed -e 's/^/      /' -e "s|${GITHUB_TOKEN}|***|g" "${errlog}.err" >&2 || true
    rm -f "${errlog}.err"
    echo "FAIL	${full_name}"
    return 0
  fi
  rm -f "${errlog}.err"
  digest="$(sha256sum < "$errlog" | cut -d' ' -f1)"
  prev=""
  [ -f "$refstate" ] && prev="$(cat "$refstate")"

  if [ "$digest" = "$prev" ] && [ -n "$prev" ]; then
    progress "unchanged ${full_name}"
    echo "SKIP	${full_name}"
    return 0
  fi

  if [ "$DRY_RUN" = "true" ]; then
    progress "DRY_RUN: would bundle+upload ${full_name}"
    echo "SKIP	${full_name}"
    return 0
  fi

  # --- 2. Mirror (incremental if we already have it) ---
  while :; do
    rc=0
    if [ -d "$target" ]; then
      progress "update ${full_name}"
      timeout -k 30 "$GIT_TIMEOUT" \
        git --git-dir="$target" remote update --prune >"$errlog" 2>&1 || rc=$?
    else
      mkdir -p "$(dirname "$target")"
      progress "clone  ${full_name}"
      timeout -k 30 "$GIT_TIMEOUT" \
        git clone --quiet --mirror "$clone_url" "$target" >"$errlog" 2>&1 || rc=$?
      # A partial clone would be mistaken for a valid mirror next run.
      [ "$rc" -ne 0 ] && rm -rf "$target"
    fi
    [ "$rc" -eq 0 ] && break
    if [ "$attempt" -ge "$MAX_RETRIES" ]; then
      warn "${full_name}: git failed after ${attempt} attempts (rc=${rc})"
      sed -e 's/^/      /' -e "s|${GITHUB_TOKEN}|***|g" "$errlog" >&2 || true
      echo "FAIL	${full_name}"
      return 0
    fi
    attempt=$((attempt + 1)); sleep "$delay"; delay=$((delay * 2))
  done

  # Keeps the mirror tidy; also makes the bundle deterministic-ish.
  git --git-dir="$target" pack-refs --all >/dev/null 2>&1 || true

  # --- 3. Bundle, and VERIFY it before trusting it ---
  mkdir -p "$WORK_DIR"
  if ! git --git-dir="$target" bundle create "$bundle" --all >"$errlog" 2>&1; then
    if grep -qi "empty bundle\|does not have any commits" "$errlog"; then
      progress "empty repo, nothing to bundle: ${full_name}"
      echo "SKIP	${full_name}"
      return 0
    fi
    warn "${full_name}: bundle creation failed"
    sed -e 's/^/      /' "$errlog" >&2 || true
    echo "FAIL	${full_name}"
    return 0
  fi
  # A backup you haven't verified is a rumour. This is cheap; always do it.
  # Needs --git-dir: `git bundle verify` requires a repository to resolve the
  # bundle's prerequisites against, and errors out without one.
  if ! git --git-dir="$target" bundle verify "$bundle" >"$errlog" 2>&1; then
    warn "${full_name}: bundle FAILED verification; not uploading"
    sed -e 's/^/      /' "$errlog" >&2 || true
    echo "FAIL	${full_name}"
    return 0
  fi

  # --- 4. Upload the bundle, then metadata ---
  if ! s3_put "$bundle" "${S3_PREFIX}/bundles/${full_name}.bundle"; then
    warn "${full_name}: bundle upload failed after ${MAX_RETRIES} attempts"
    echo "FAIL	${full_name}"
    return 0
  fi
  local bundle_kb
  bundle_kb=$(( $(stat -c%s "$bundle") / 1024 ))
  progress "stored ${full_name} ($(human_kb "$bundle_kb") bundle)"

  if [ -f "$metafile" ]; then
    # Record what we know at backup time; when a repo is deleted, its
    # description and topics vanish with it.
    local tmpmeta="${metafile}.up"
    jq --arg ts "$(date -Is)" --arg d "$digest" --argjson kb "$bundle_kb" \
       '. + {backed_up_at: $ts, ref_digest: $d, bundle_kb: $kb, status: "present"}' \
       "$metafile" > "$tmpmeta" 2>/dev/null || cp "$metafile" "$tmpmeta"
    if ! s3_put "$tmpmeta" "${S3_PREFIX}/meta/${full_name}.json"; then
      warn "${full_name}: metadata upload failed (bundle is safe)"
    else
      mv -f "$tmpmeta" "$metafile"
    fi
    rm -f "$tmpmeta"
  fi

  # --- 5. LFS objects, if enabled (bundles never contain them) ---
  if [ "$MIRROR_LFS" = "true" ]; then
    local lfsfail="${STATE_DIR}/lfs_failed/${safe}"
    local skip_lfs=false
    if [ -f "$lfsfail" ]; then
      local age_h=$(( ( $(date +%s) - $(cat "$lfsfail") ) / 3600 ))
      [ "$age_h" -lt "$LFS_RETRY_AFTER_HOURS" ] && skip_lfs=true
    fi
    if [ "$skip_lfs" = "true" ]; then
      progress "lfs on cooldown, skipping: ${full_name}"
    elif ! timeout -k 30 "$LFS_TIMEOUT" \
           git --git-dir="$target" lfs fetch --all >"$errlog" 2>&1; then
      warn "${full_name}: git-lfs fetch failed; LFS payload not backed up"
      sed -e 's/^/      /' -e "s|${GITHUB_TOKEN}|***|g" "$errlog" >&2 || true
      mkdir -p "$(dirname "$lfsfail")"; date +%s > "$lfsfail"
      # Git history IS safely archived, so this is not a repo-level failure --
      # it is reported separately so it cannot hide inside the fail count.
      echo "LFSFAIL	${full_name}"
      return 0
    else
      rm -f "$lfsfail"
      if [ -d "${target}/lfs/objects" ] && [ "$DRY_RUN" != "true" ]; then
        aws "${S3_ARGS[@]}" s3 sync --only-show-errors \
          "${target}/lfs/objects" "s3://${S3_BUCKET}/${S3_PREFIX}/lfs/${full_name}" \
          >/dev/null 2>&1 || warn "${full_name}: LFS object upload had errors"
      fi
    fi
  fi

  # Written last, and only on success: a failed upload leaves the old digest so
  # the repo is retried next run instead of being wrongly considered current.
  mkdir -p "$(dirname "$refstate")"
  echo "$digest" > "$refstate"
  echo "OK	${full_name}"
  return 0
}

if [ "${1:-}" = "--backup-one" ]; then
  backup_one "$2" "$3"
  exit 0
fi

# ---- GitHub API ------------------------------------------------------------
hdr_val() {
  # Case-insensitive header lookup against a curl -D dump; last wins.
  # Avoids awk IGNORECASE, which busybox awk does not support.
  tr -d '\r' < "$1" | awk -v want="$2" '{ k=tolower($1) } k==want":" { v=$2 } END{ print v }'
}

# Writes the body to $2. Honors Retry-After / x-ratelimit-reset; retries
# transient failures; fails hard on auth errors (retrying won't help).
api_get() {
  local url="$1" body="$2"
  local hdr code attempt=1 delay=5 wait_s remaining reset now waits=0
  hdr="$(mktemp)"
  # shellcheck disable=SC2064
  trap "rm -f '$hdr'" RETURN
  while :; do
    code="$(curl -sS -o "$body" -D "$hdr" -w '%{http_code}' \
      --max-time "$HTTP_TIMEOUT" \
      -H "Authorization: Bearer ${GITHUB_TOKEN}" \
      -H "Accept: application/vnd.github+json" \
      -H "X-GitHub-Api-Version: 2022-11-28" \
      "$url" 2>/dev/null)" || code=000
    case "$code" in
      200) return 0 ;;
      401) die "GitHub returned 401 — GITHUB_TOKEN is invalid or expired." ;;
      403|429)
        remaining="$(hdr_val "$hdr" x-ratelimit-remaining)"
        reset="$(hdr_val "$hdr" x-ratelimit-reset)"
        wait_s="$(hdr_val "$hdr" retry-after)"
        if [ -z "$wait_s" ] && [ "$remaining" = "0" ] && [ -n "$reset" ]; then
          now="$(date +%s)"; wait_s=$((reset - now + 5))
        fi
        if [ -n "$wait_s" ] && [ "$wait_s" -gt 0 ] 2>/dev/null; then
          [ "$wait_s" -gt 3600 ] && die "Rate limit reset is ${wait_s}s away; giving up."
          waits=$((waits + 1))
          [ "$waits" -gt "$MAX_RATE_WAITS" ] && \
            die "Still rate limited after ${MAX_RATE_WAITS} waits; giving up this run."
          warn "Rate limited by GitHub; waiting ${wait_s}s (${waits}/${MAX_RATE_WAITS})..."
          sleep "$wait_s"; continue
        fi
        die "GitHub returned 403 — token lacks the required scope for $url"
        ;;
      404) die "GitHub returned 404 for $url" ;;
    esac
    if [ "$attempt" -ge "$MAX_RETRIES" ]; then
      die "GitHub API failed after ${attempt} attempts (last status ${code})"
    fi
    warn "GitHub API status ${code}; retrying in ${delay}s"
    attempt=$((attempt + 1)); sleep "$delay"; delay=$((delay * 2))
  done
}

# Like api_get but NEVER fatal -- just echoes the status code. Needed to ask
# "is this repo gone?", where 404 is the answer, not an error.
api_probe() {
  curl -sS -o /dev/null -w '%{http_code}' \
    --max-time "$HTTP_TIMEOUT" \
    -H "Authorization: Bearer ${GITHUB_TOKEN}" \
    -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" \
    "$1" 2>/dev/null || echo 000
}

# Writes the raw starred-repo JSON array to $1 (all pages concatenated).
fetch_starred_json() {
  local out="$1" page=1 body count
  body="$(mktemp)"
  # shellcheck disable=SC2064
  trap "rm -f '$body'" RETURN
  echo '[]' > "$out"
  while [ "$page" -le "$MAX_PAGES" ]; do
    api_get "https://api.github.com/user/starred?per_page=100&page=${page}" "$body"
    # An error object also has a length, so the type must be checked first --
    # otherwise a non-array response paginates forever.
    if ! jq -e 'type == "array"' "$body" >/dev/null 2>&1; then
      die "Unexpected GitHub response on page ${page}: $(head -c 200 "$body")"
    fi
    count="$(jq 'length' "$body")"
    [ "$count" -eq 0 ] && return 0
    jq -s '.[0] + .[1]' "$out" "$body" > "${out}.tmp" && mv "${out}.tmp" "$out"
    page=$((page + 1))
  done
  warn "Hit MAX_PAGES=${MAX_PAGES}; star list may be truncated."
}

# ---- Vanished-repo detection ----------------------------------------------
# The whole point of this tool. A repo deleted from GitHub silently disappears
# from the star list, so absence must be investigated rather than ignored.
detect_vanished() {
  local current="$1" known="${STATE_DIR}/known_repos" gone_log="${STATE_DIR}/gone_repos"
  local name code vanished=0 deleted=0 unstarred=0
  [ -f "$known" ] || { cp "$current" "$known"; return 0; }

  while IFS= read -r name; do
    [ -z "$name" ] && continue
    grep -qxF "$name" "$current" && continue
    vanished=$((vanished + 1))
    code="$(api_probe "https://api.github.com/repos/${name}")"
    case "$code" in
      404|451)
        deleted=$((deleted + 1))
        log "*** ${name} is GONE from GitHub (HTTP ${code}) — the archived bundle is now the only copy."
        printf '%s\t%s\thttp_%s\n' "$(date -Is)" "$name" "$code" >> "$gone_log"
        # Tombstone the metadata in S3 so the catalog reflects reality.
        # Two separate 'local's: on one line, $safe would not yet be set.
        local safe="${name//\//__}"
        local mf="${STATE_DIR}/meta/${safe}.json"
        if [ -f "$mf" ]; then
          jq --arg ts "$(date -Is)" --arg c "$code" \
             '. + {status: "gone_from_github", gone_detected_at: $ts, gone_http: $c}' \
             "$mf" > "${mf}.t" && mv "${mf}.t" "$mf"
          s3_put "$mf" "${S3_PREFIX}/meta/${name}.json" \
            || warn "${name}: tombstone upload failed"
        fi
        ;;
      200)
        unstarred=$((unstarred + 1))
        log "  ${name} left your star list but still exists on GitHub (un-starred). Bundle retained."
        ;;
      *)
        warn "${name} vanished from stars; could not determine status (HTTP ${code}). Bundle retained."
        ;;
    esac
  done < "$known"

  if [ "$vanished" -gt 0 ]; then
    log "Vanished from star list: ${vanished} (${deleted} deleted from GitHub, ${unstarred} un-starred)."
  fi
  VANISHED_DELETED="$deleted"
  # Repos still starred, plus any we've tombstoned, stay known.
  cp "$current" "$known"
  return 0
}

build_manifest() {
  local out="$1"
  # Slurp every metadata file we hold into one catalog.
  # shellcheck disable=SC2016  # single quotes are the jq program, not shell
  if ! find "${STATE_DIR}/meta" -name '*.json' -type f -print0 2>/dev/null \
       | xargs -0 -r jq -s --arg ts "$(date -Is)" \
           '{generated_at: $ts, repo_count: length, repos: .}' > "$out" 2>/dev/null; then
    echo '{"repos":[]}' > "$out"
  fi
}

# ---- Main ------------------------------------------------------------------
VANISHED_DELETED=0

run_backup() {
  local started
  started="$(date +%s)"
  mkdir -p "$DEST" "$WORK_DIR" "$STATE_DIR/refs" "$STATE_DIR/meta" "$STATE_DIR/lfs_failed"
  # Stale bundles from a killed run would otherwise accumulate.
  rm -f "${WORK_DIR:?}"/*.bundle 2>/dev/null || true

  local work
  work="$(mktemp -d)"
  # shellcheck disable=SC2064
  trap "rm -rf '$work'" RETURN

  log "Fetching starred repositories..."
  fetch_starred_json "$work/stars.json"
  local total
  total="$(jq 'length' "$work/stars.json")"
  log "Found ${total} starred repositories."
  if [ "$total" -eq 0 ]; then
    warn "Star list is empty; doing nothing (never treated as 'delete everything')."
    HC_SUMMARY="star list empty; run aborted"
    return 1
  fi

  # --- select, and stage per-repo metadata in one jq pass ---
  local full_name clone_url size_kb meta skipped=0 filtered=0 est_kb=0
  : > "$work/valid.tsv"; : > "$work/current.txt"
  while IFS= read -r -d '' full_name && IFS= read -r -d '' clone_url \
        && IFS= read -r -d '' size_kb && IFS= read -r -d '' meta; do
    if ! valid_full_name "$full_name"; then
      warn "skipping repo with unexpected name: ${full_name}"; skipped=$((skipped + 1)); continue
    fi
    if ! valid_clone_url "$clone_url"; then
      warn "skipping ${full_name}: unexpected clone URL ${clone_url}"; skipped=$((skipped + 1)); continue
    fi
    case "$size_kb" in ''|*[!0-9]*) size_kb=0 ;; esac
    printf '%s\n' "$full_name" >> "$work/current.txt"

    if [ -n "$INCLUDE_REPOS" ] && ! matches_any "$full_name" "$INCLUDE_REPOS"; then
      filtered=$((filtered + 1)); continue
    fi
    if matches_any "$full_name" "$EXCLUDE_REPOS"; then
      progress "excluded ${full_name}"; filtered=$((filtered + 1)); continue
    fi
    if [ "$MAX_REPO_SIZE_MB" -gt 0 ] && [ "$size_kb" -gt $(( MAX_REPO_SIZE_MB * 1024 )) ]; then
      progress "too large, skipping ${full_name} ($(human_kb "$size_kb"))"
      filtered=$((filtered + 1)); continue
    fi
    printf '%s\n' "$meta" > "${STATE_DIR}/meta/${full_name//\//__}.json"
    est_kb=$((est_kb + size_kb))
    printf '%s\t%s\n' "$full_name" "$clone_url" >> "$work/valid.tsv"
  done < <(jq -j '.[] | select(.full_name and .clone_url)
      | .full_name + "\u0000" + .clone_url + "\u0000" + ((.size // 0)|tostring) + "\u0000"
        + ({full_name, html_url, description, topics, language,
            license: (.license.spdx_id // null), stargazers_count, forks_count,
            default_branch, fork, archived, created_at, updated_at, pushed_at,
            size, homepage, owner: .owner.login} | tojson) + "\u0000"' \
      "$work/stars.json")

  local selected
  selected="$(wc -l < "$work/valid.tsv" | tr -d ' ')"
  [ "$(( filtered + skipped ))" -gt 0 ] && \
    log "Selected ${selected} of ${total} repos (${filtered} filtered, ${skipped} invalid)."

  if [ "$selected" -eq 0 ]; then
    warn "No repos selected out of ${total} starred; check INCLUDE_REPOS/EXCLUDE_REPOS/MAX_REPO_SIZE_MB."
    HC_SUMMARY="no repos selected out of ${total} starred"
    return 1
  fi

  if [ "$DRY_RUN" = "true" ]; then
    log "DRY_RUN: ${selected} repos selected; GitHub reports $(human_kb "$est_kb") of git data."
    log "DRY_RUN: local mirrors will use about that much in ${DEST}."
    log "DRY_RUN: S3 gets one bundle per repo under s3://${S3_BUCKET}/${S3_PREFIX}/bundles/"
    log "DRY_RUN: probing which repos actually changed (no clones, no uploads)..."
  fi

  log "Processing ${selected} repos with ${JOBS} workers (unchanged repos are skipped)..."
  local ok fail skip lfsfail xargs_rc=0
  tr '\t' '\n' < "$work/valid.tsv" \
    | xargs -r -n2 -P "$JOBS" bash "$0" --backup-one \
    > "$work/results.tsv" || xargs_rc=$?

  ok="$(grep -c '^OK' "$work/results.tsv" || true)"
  skip="$(grep -c '^SKIP' "$work/results.tsv" || true)"
  fail="$(grep -c '^FAIL' "$work/results.tsv" || true)"
  lfsfail="$(grep -c '^LFSFAIL' "$work/results.tsv" || true)"
  log "Archived ${ok} changed, skipped ${skip} unchanged, ${fail} failed, ${lfsfail} LFS-incomplete."

  # Every dispatched repo must report exactly once. A shortfall means workers
  # died silently, which must not be recorded as success.
  if [ "$xargs_rc" -ne 0 ] || [ "$(( ok + skip + fail + lfsfail ))" -ne "$selected" ]; then
    warn "worker pool unaccounted for: ${ok}+${skip}+${fail}+${lfsfail} != ${selected} dispatched (xargs rc=${xargs_rc})"
    HC_SUMMARY="worker pool unaccounted for; run not recorded as successful"
    return 1
  fi

  # --- the reason this tool exists ---
  detect_vanished "$work/current.txt"

  if [ "$DRY_RUN" = "true" ]; then
    HC_SUMMARY="dry run: ${selected} selected, est $(human_kb "$est_kb")"
    return 0
  fi

  build_manifest "$work/manifest.json"
  s3_put "$work/manifest.json" "${S3_PREFIX}/manifest.json" \
    || warn "manifest upload failed (bundles are safe)"
  cp -f "$work/manifest.json" "${STATE_DIR}/manifest.json" 2>/dev/null || true

  local elapsed=$(( $(date +%s) - started )) disk
  disk="$(du -sk "$DEST" 2>/dev/null | cut -f1)"
  date -Is > "$STATE_DIR/last_success"
  printf 'archived=%s unchanged=%s fail=%s lfs_fail=%s filtered=%s invalid=%s deleted_from_github=%s duration_s=%s disk_kb=%s\n' \
    "$ok" "$skip" "$fail" "$lfsfail" "$filtered" "$skipped" "$VANISHED_DELETED" \
    "$elapsed" "$disk" > "$STATE_DIR/last_run"
  log "Done in ${elapsed}s. Local mirrors: $(human_kb "$disk")."
  HC_SUMMARY="archived=${ok} unchanged=${skip} fail=${fail} lfs_fail=${lfsfail} deleted_from_github=${VANISHED_DELETED} duration_s=${elapsed}"
  return 0
}

do_run() {
  local rc=0
  HC_SUMMARY=""
  hc_ping start
  run_backup || rc=$?
  if [ "$rc" -eq 0 ]; then
    hc_ping "" "${HC_SUMMARY:-completed}"
  else
    hc_ping fail "${HC_SUMMARY:-run failed with status ${rc}}"
  fi
  return "$rc"
}

# ---- Signal handling -------------------------------------------------------
shutdown() {
  log "Received shutdown signal; exiting."
  pkill -P $$ 2>/dev/null || true
  exit 0
}
trap shutdown INT TERM

# Validated with a bare exit rather than die(): die() pings, and pinging with a
# style we just rejected only emits a confusing second warning.
case "$HEALTHCHECK_STYLE" in
  healthchecks|simple) ;;
  *) log "FATAL: HEALTHCHECK_STYLE must be 'healthchecks' or 'simple', got '${HEALTHCHECK_STYLE}'" >&2
     exit 1 ;;
esac

# This tool never deletes from S3 -- that is the entire point. If a repo is
# deleted from GitHub it also disappears from your star list, so any
# "prune what's no longer starred" behaviour would destroy the one copy left.
if [ "${DELETE_REMOVED:-false}" = "true" ]; then
  warn "DELETE_REMOVED=true is IGNORED: deleting un-starred repos would erase the"
  warn "backup of any repo GitHub removes, which is what this tool exists to prevent."
fi

setup_git_auth
[ -n "$HEALTHCHECK_URL" ] && log "Health pings enabled (style: ${HEALTHCHECK_STYLE})."

rc=0
do_run || rc=$?
if [ "$RUN_ONCE" = "true" ]; then
  exit "$rc"
fi

while :; do
  # Schedule from the interval, not from "after the work finished", so a slow
  # run doesn't drift the next one later and later.
  now="$(date +%s)"
  next=$(( (now / (INTERVAL_HOURS * 3600) + 1) * (INTERVAL_HOURS * 3600) ))
  sleep_for=$(( next - now ))
  [ "$sleep_for" -lt 60 ] && sleep_for=$(( sleep_for + INTERVAL_HOURS * 3600 ))
  log "Sleeping ${sleep_for}s until next run..."
  # Backgrounded so the trap fires immediately instead of after the sleep.
  sleep "$sleep_for" &
  wait $! || true
  do_run || true
done
