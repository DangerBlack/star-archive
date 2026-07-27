FROM alpine:3.20

# bash      - the script (arrays, [[ ]], process substitution)
# git       - cloning/mirroring
# git-lfs   - fetching LFS objects when MIRROR_LFS=true (pointers alone are useless)
# curl      - GitHub API calls
# jq        - parsing API JSON
# aws-cli   - s3 sync (works against any S3-compatible endpoint)
# coreutils - GNU date -Is / timeout, which busybox's versions don't fully match
# procps    - pkill for clean shutdown of worker children
RUN apk add --no-cache \
      bash \
      git \
      git-lfs \
      curl \
      jq \
      aws-cli \
      coreutils \
      procps \
      ca-certificates \
      tzdata

COPY backup.sh /usr/local/bin/backup.sh
RUN chmod 0755 /usr/local/bin/backup.sh

# Persist this so daily runs only fetch deltas instead of re-cloning everything.
VOLUME ["/data"]

# Reports the last successful run so an orchestrator can spot a wedged loop.
# Stale threshold = 2x the default 24h interval. The start period is generous
# because the very first run clones everything and can take hours.
HEALTHCHECK --interval=5m --timeout=10s --start-period=24h --retries=3 \
  CMD test -f /data/state/last_success \
      && test "$(( $(date +%s) - $(date -d "$(cat /data/state/last_success)" +%s) ))" -lt 172800

ENTRYPOINT ["/usr/local/bin/backup.sh"]
