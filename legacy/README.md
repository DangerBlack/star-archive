# legacy/

`backup.sh` is the original bash implementation. It is **superseded by the Go
binary** in `cmd/star-archive` and is kept only as a reference and as a second
subject for the test suite.

It still passes the full spec:

```bash
IMPL=shell ./test/run-tests.sh
```

It is not built into the image and receives no new features. It was retired
because at ~690 lines with 10 `jq` invocations it had outgrown bash: five real
bugs in this project traced directly to untyped text on stdout being used as
both a log and a return channel. See the "Port to Go" section of `CLAUDE.md`.
