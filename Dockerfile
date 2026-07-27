# ---- build ------------------------------------------------------------------
FROM golang:1.24-alpine AS build

WORKDIR /src
# Copy manifests first so dependency download is cached separately from source.
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
# CGO_ENABLED=0 gives a fully static binary, so the runtime image needs no libc
# beyond what git itself uses.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/star-archive ./cmd/star-archive

# ---- runtime ----------------------------------------------------------------
FROM alpine:3.20

# git     - clone/mirror/bundle; the archiver shells out to it deliberately,
#           so that bundles are produced by real git, not a reimplementation
# git-lfs - only used when MIRROR_LFS=true
# ca-certificates - TLS to github.com and the S3 endpoint
#
# Note there is no aws-cli and no Python: S3 is spoken natively by the binary.
RUN apk add --no-cache git git-lfs ca-certificates tzdata

COPY --from=build /out/star-archive /usr/local/bin/star-archive

# safe.directory must come from a config FILE: git ignores it from -c and from
# GIT_CONFIG_*, since honoring it there would defeat the ownership check. Set it
# system-wide at build time (as root) so mirrors on a volume owned by another uid
# are usable without needing a writable config at runtime.
RUN git config --system --add safe.directory '*'

# Run unprivileged. git is fetching and parsing packfiles from thousands of
# untrusted repositories, which is the last thing that should happen as root.
RUN addgroup -g 10001 -S archive \
 && adduser -u 10001 -S -G archive -h /home/archive archive \
 && mkdir -p /data /home/archive \
 && chown -R archive:archive /data /home/archive
USER archive:archive
ENV HOME=/home/archive

VOLUME ["/data"]

# Reports the last successful run so an orchestrator can spot a wedged loop.
# The threshold tracks INTERVAL_HOURS (default 168h weekly) with a 2x margin,
# rather than being a fixed number that silently disagrees with the schedule.
HEALTHCHECK --interval=15m --timeout=10s --start-period=24h --retries=3 \
  CMD star-archive -healthcheck || exit 1

ENTRYPOINT ["/usr/local/bin/star-archive"]
