# Measuring a synthetic read

Use Linux with readable `/proc/PID/smaps_rollup`, Go 1.27.5 and the pinned
Go SDK. The driver starts copies of itself connected by pipes. No service is
needed. Run `go test -race ./...` separately to check protocol compatibility.

| Mode | Work per client |
| --- | --- |
| `backend` | Read the fixture directly in the driver. Timings include clock overhead. |
| `direct` | Launch an adapter and exchange MCP messages over stdio. |
| `bridged` | Add one process that copies bytes in both directions. |

Record the source revision, kernel, architecture, tool versions, CPU allocation,
memory limit and other load. Start small. Stop if memory is tight or a batch
fails. At 50 clients the bridged batch starts 100 children.

```bash
set -e
dir=$(mktemp -d)
go build -o "$dir/bench" ./cmd/pr-guard-bench
export GOMAXPROCS=2
for n in 1 10 25 50; do
  for run in 1 2 3; do
    for mode in backend direct bridged; do
      "$dir/bench" -mode="$mode" -n="$n"
    done
  done
done > "$dir/samples.jsonl"
```

Each JSON line covers one completed batch. Record failures separately with
mode, size and diagnostic. Never substitute zero for missing measurements.

- `initialize_ms` and `startup_list_ms` measure elapsed time from child launch
  through the 2025-06-18 handshake and first `tools/list`, respectively.
  `burst_ms` measures wall time until all first lists arrive.
- After `first_status_ms` for PR 1, each client makes five synchronized warm
  reads and lists. Pool `warm_status_ms` and `warm_list_ms` separately. Report
  the median and p90 (sorted rank `ceil(0.9 × count)`, starting at 1). Three
  25-client batches give 75 startups and 375 of each warm operation per MCP
  mode. Timings in a burst are correlated.
- After the calls, sum adapter and bridge `pss_kib` (proportional set size)
  per batch. Divide by the client count and report the median across batches.
  `private_kib` sums private clean and dirty pages. Keep the driver separate.
  The backend alone has no child, handshake or catalog.

The six-tool fixture performs no disk or network requests. These measurements
include client processing and scheduling. They cannot predict forge latency.
