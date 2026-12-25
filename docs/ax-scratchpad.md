# Notes on building and testing

Small obstacles that cost time before. Add a line when you hit a new one.

- `/tmp` is a `tmpfs` (RAM and swap) on many Linux systems: never write large temporary files there or build GiB-scale synthetic fixtures in memory. Run ad-hoc Go stress and measurement scripts with `GOMEMLIMIT` or a cgroup `MemoryMax`.
- `TestRclonePutObject` uses S3 flags that rclone 1.60.1, the version packaged by Debian, does not have. Use the official 1.76.1 release.
- `scripts/ci-cache` holds a linux/amd64 build cache, so it does not help on arm64. Compiling `github.com/gotd/td/tg` there takes about 5.3 GB of RAM: run the packages that import gotd with `SAFE_GO_MEM=8G scripts/safe-go …`. The local cache makes later runs cheap.
- `scripts/safe-go … ./...` leaves out every package that depends on gotd when the CI cache is missing, `internal/api` included, and names them. Run those explicitly. `internal/api` is faster as a compiled test binary in shards (`go test -c`, then `-test.run`): under a minute instead of two.
