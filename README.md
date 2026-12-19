# rotatelogs

[![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/shengyanli1982/rotatelogs)

cli tool: receives process output from stdin pipe, writes byte-for-byte to rotating log files. No parsing, filtering, or modification; fixed memory, near-real-time heartbeat flush; Linux / macOS / Windows.

```bash
myapp 2>&1 | rotatelogs [flags] <filename-pattern>
```

## Quick Start

### Installation

```bash
# Requires Go 1.25+
go install github.com/shengyanli1982/rotatelogs@latest
```

Or build from source:

```bash
git clone https://github.com/shengyanli1982/rotatelogs.git
cd rotatelogs
go build -o rotatelogs .
```

Or precompile releases with the Makefile (requires the `zip` command):

```bash
make release
```

`make build` produces binaries for 4 platforms to `dist/`; `make release` additionally packs zips. Version defaults to `git describe`, overridable with `make VERSION=v1.2.3 release`.

### Running

A minimal runnable example:

```bash
echo "hello" | rotatelogs 'logs/app-%Y-%m-%d.log'
```

It exits gracefully (exit 0) on stdin EOF, and the log lands in `logs/app-YYYY-MM-DD.log` (parent directories are created automatically).

Common combinations:

```bash
# Daily rotation, keep 30 archives with gzip compression
myapp 2>&1 | rotatelogs --max-backups 30 --compress '/var/log/myapp/app-%Y-%m-%d.log'

# Fixed file name, rotate at 50 MB, keep 7 days
myapp 2>&1 | rotatelogs -t 0 -s 50 -a 7 '/var/log/myapp/app.log'
```

## Usage

```
rotatelogs [flags] <filename-pattern>
```

A single command with no subcommands. `filename-pattern` is a required positional argument that uses strftime placeholders to name the log files; missing parent directories are created automatically.

### Flags

| Flag              | Short | Type     | Default | Description                                                                                             |
| ----------------- | ----- | -------- | ------- | ------------------------------------------------------------------------------------------------------- |
| `--max-size`      | `-s`  | uint     | 100     | Maximum size in MB of a single log file; 0 disables the size limit.                                     |
| `--byte-align`    |       | bool     | true    | Align size-based rotation to line boundaries. ON: `--max-size` becomes a soft limit and files may overshoot to the end of the current line; OFF: split at exact byte offsets. |
| `--rotation-time` | `-t`  | duration | 24h     | Time-based rotation period; 0 disables time-based rotation. With a placeholder-free pattern, an implicit default downgrades to size-only (warning). |
| `--max-backups`   | `-b`  | int      | 0       | Maximum number of rotated log files to retain; 0 retains all files.                                     |
| `--max-age`       | `-a`  | int      | 0       | Maximum number of days to retain rotated log files; 0 retains files of any age.                         |
| `--compress`      | `-z`  | bool     | false   | Compress rotated log files asynchronously with gzip.                                                   |
| `--compress-delay`|       | bool     | false   | Keep the most recently rotated archive uncompressed for cross-rotation readers such as tail -f; it is compressed via backlog compensation only after a newer archive exists (requires --compress). |
| `--stats-file`    |       | string   | ""      | Experimental: atomically write a JSON statistics snapshot (8 pinned fields, version 1) to this literal path after each rotation or compression completion; empty disables the stats output. |
| `--symlink`       | `-l`  | string   | ""      | Maintain a symbolic link at this path pointing to the current log file.                                 |
| `--verbose`       | `-v`  | bool     | false   | Print rotation events to stderr.                                                                        |
| `--local-time`    |       | bool     | false   | Use local time instead of the default UTC.                                                              |

Constraints:

- At least one of `--max-size` and `--rotation-time` must be > 0
- When `--rotation-time` > 0, pattern must contain a time placeholder; left at its implicit default (24h) with `--max-size` > 0, the mismatch downgrades to size-only rotation with a one-line warning — an explicitly passed `--rotation-time` remains a startup error
- `--max-age` upper bound: 365000 days (≈1000 years), rejected at startup to prevent overflow
- `--rotation-time` accepts standard Go durations (`h`/`m`/`s`, e.g. `12h`, `1h30m`)
- `--compress-delay` requires `--compress`; passing it without `--compress` is a startup error (exit 1)
- `--stats-file` takes a literal path — it is never rendered through the strftime pattern; relative paths resolve against the process working directory

### filename-pattern (strftime format)

Only the following six strftime placeholders are shared with Apache rotatelogs / cronolog / logrotate — a pattern-subset compatibility, not full compatibility:

| Placeholder | Meaning              | Example output |
| ----------- | -------------------- | -------------- |
| `%Y`        | Four-digit year      | 2026           |
| `%m`        | Two-digit month      | 11             |
| `%d`        | Two-digit day        | 13             |
| `%H`        | Two-digit hour (24h) | 14             |
| `%M`        | Two-digit minute     | 30             |
| `%S`        | Two-digit second     | 00             |

Only the six placeholders above are supported; **`%%` escaping is not supported**: `%%` is emitted verbatim, unrecognized `%X` is left as-is. Compatibility with Apache rotatelogs is limited to this six-token strftime pattern subset — the CLI flag surface is **not** compatible (the `-l` and `-t` short flags carry opposite semantics: here `-l` = `--symlink`, `-t` = `--rotation-time`). Take care when migrating from Apache rotatelogs.

Examples:

- `/var/log/app/app-%Y-%m-%d.log` → daily: `app-2026-11-13.log`
- `/var/log/app/app-%Y-%m-%dT%H.log` → hourly: `app-2026-11-13T14.log`
- `/var/log/app/%Y/%m/app-%d.log` → archive by directory: `2026/11/app-13.log`
- `logs/app-%Y%m%d-%H%M%S.log` → second precision: `app-20261113-143000.log`

When the pattern contains no placeholders, a fixed file name is used, and rotated outputs get a sequence-number suffix: `app.log` → `app.log.1` → `app.log.2` … Use `-t 0` for explicit size-only rotation; leaving `--rotation-time` at its implicit default also runs size-only (downgraded with a warning).

**Limitations**:

- Pattern literals must not contain glob metacharacters `*`, `?`, `[` (plus `\` on Unix) — startup rejected (cleanup uses glob matching, metacharacters cause failures or accidental deletions)
- When cleanup is enabled, pattern base name must start with a literal ("prefix anchor") — names starting with a placeholder are rejected. Example: `app-%Y-%m-%d.log` passes; `%Y-%m-%d.log` rejected (glob becomes `*-*-*.log`)

**Pattern selection advice**: Prefer patterns with time placeholders, or configure `--max-backups`/`--max-age` — both bound sequence-number probing. Fixed file name + `-t 0` without cleanup: probing cost grows linearly with archive count (≈ +2.3µs/archive/rotation).

## Usage Examples

```bash
# Basic usage: daily rotation with a 100 MB size cap
myapp 2>&1 | rotatelogs '/var/log/myapp/app-%Y-%m-%d.log'

# Full setup
myapp 2>&1 | rotatelogs \
  --max-size 200 \
  --rotation-time 12h \
  --max-backups 30 \
  --max-age 7 \
  --compress \
  --symlink /var/log/myapp/current.log \
  --verbose \
  --local-time \
  '/var/log/myapp/app-%Y-%m-%d.log'

# Size-only rotation (time-based rotation disabled)
myapp 2>&1 | rotatelogs -t 0 -s 50 '/var/log/myapp/app.log'

# Time-only rotation (size-based rotation disabled)
myapp 2>&1 | rotatelogs -s 0 -t 1h '/var/log/myapp/app-%Y-%m-%dT%H.log'

# Archive by directory (cronolog-style)
myapp 2>&1 | rotatelogs '/var/log/myapp/%Y/%m/%d/access.log'

# Delayed compression: newest archive stays uncompressed for tail -f / legacy collectors
myapp 2>&1 | rotatelogs --compress --compress-delay '/var/log/myapp/app-%Y-%m-%dT%H.log'

# Full combination: backlog compensation + delayed compression + stats output
myapp 2>&1 | rotatelogs \
  -s 100 --compress --compress-delay \
  --stats-file /var/log/myapp/stats.json \
  --verbose \
  '/var/log/myapp/app-%Y-%m-%dT%H.log'

# Consume the stats snapshot (external tools poll on their own; no polling interface is provided)
cat /var/log/myapp/stats.json
```

## Exit Codes

| Exit code | Meaning                                                        |
| --------- | -------------------------------------------------------------- |
| 0         | Normal exit (stdin EOF or a termination signal received)       |
| 1         | Startup failure (invalid arguments, cannot create files, etc.) |
| 2         | Runtime I/O error (disk full, permission problems, etc.)       |

Error messages are printed to stderr with `rotatelogs: ` prefix. Auxiliary operation failures (cleanup/compression/symlink) only warn under `--verbose`.

## Signal Behavior

| Signal  | Behavior                                                 | Platform      |
| ------- | -------------------------------------------------------- | ------------- |
| SIGHUP  | Force rotation: sets a flag, triggered on the next write | Unix only     |
| SIGTERM | Graceful shutdown: flush → close → exit(0)               | Unix only     |
| SIGINT  | Graceful shutdown: flush → close → exit(0)               | All platforms |

Notes:

- stdin EOF also triggers graceful shutdown
- Main loop blocks on stdin read; signals take effect when the current read unblocks

## Rotation Behavior

- Time rotation aligns to natural boundaries: `-t 24h` at midnight, `-t 1h` on the hour (not "start + period")
- Size-based cuts align to line ends by default (`--byte-align=true`): files may overshoot `--max-size` to the end of the current line, and a line longer than `--max-size` is never split. With `--byte-align=false`, single writes crossing `--max-size` are split at the exact byte offset, keeping files ≤ max-size. With `--byte-align=true` and `--max-size > 0`, an existing non-empty file must also be readable — it is opened read-write and its last byte is read at startup to restore line alignment across restarts, so a write-only (e.g. `0222`) file fails startup with exit(1)
- File name collisions get `.1`/`.2` suffixes; released numbers are reused
- Initial file opened in append mode, restarts are idempotent
- Cronolog-style empty directories (e.g. `%Y/%m/%d/access.log`) are reclaimed automatically
- Heartbeat idle flush: buffered data hits disk within ≤2s (300ms heartbeat, 2s idle timeout) — `tail -f` works in near real time; bursts are automatically batched by the 64KB buffer

**Known limitations**:

- DST switch days: rotation points drift by 1 hour (not cumulative, UTC unaffected)
- Clock step-back: archive mtime clamped to current time for retention evaluation
- `--compress` hard-kill may leave corrupt `.gz`, cleanup policies age them out naturally
- Active file deleted externally: writes go to orphaned inode until next rotation
- Single instance per directory contract, concurrent behavior undefined
- Cleanup uses glob shape matching — **do not point patterns at directories shared with other systems**
- Hard-kill loses at most ~2s of buffered data (heartbeat idle flush bounds the loss window; graceful shutdown flushes everything)
- Transient flush failures (disk full, brief NFS outage) self-heal: buffered data is retained and every later flush retries the underlying write, so it lands intact once the fault clears; while the fault persists, writes that need buffer space fail fast

## Compression

With `--compress`, rotated archives are gzip-compressed asynchronously. On top of the direct compression at rotation time, a **backlog compensation** mechanism guards against failures:

- A compression attempt that fails, or is skipped because another compression is in flight, leaves the archive uncompressed and marks the backlog
- Later archive scans rediscover pending archives and compensate them oldest-first (FIFO), at most one per scan; a failing archive is retried up to 3 attempts in total, after which it is abandoned with a `rotatelogs: compress give up <path> after 3 attempts` warning (verbose only)
- While compression throughput ≥ archive production rate, the backlog converges to 0; sustained overload grows it (inherent bound of the single-concurrency design), observable via `compress_pending` in the stats file — never silent

`--compress-delay` (requires `--compress`) keeps the **most recently rotated archive uncompressed** so cross-rotation readers (`tail -f`, legacy collectors) can still read it; it is compressed via backlog compensation only after a newer archive exists. Nothing is persisted: after a restart, the newest uncompressed archive is re-identified as delayed by the same rule. Delayed archives are not exempt from cleanup — `--max-backups`/`--max-age` delete them regardless of compression state.

**Known limitations**:

- At shutdown, archives still awaiting compensation remain uncompressed until the next rotation performed by a subsequent process run (Close never starts new compensations; it only waits for the in-flight one)
- The "most recent archive" decision of `--compress-delay` shares cleanup's ModTime-based ordering: an external `touch` or a clock step-back can misidentify the newest archive (future mtimes are clamped to the current time, same policy as cleanup)
- With `--compress-delay` on and no cleanup configured (neither `--max-backups` nor `--max-age`): archive scans run at startup and afterwards only when a compression failure/skip marks the backlog, so an archive released from the delayed state (a newer archive appeared) is not compensated within the current process lifetime if no such event occurs. Restarting recovers it naturally (each scan compensates at most one archive, oldest first). Configuring `--max-backups` or `--max-age` makes every rotation scan and removes this limitation
- Windows only: removing the source file after a successful compression may fail on handle-sharing conflicts. The bounded retry (max 3 attempts) creates a fresh `.gz` per attempt via sequence probing (`.1.gz`, `.2.gz`, …), so duplicate `.gz` copies and a leftover source file may remain; after the attempt limit the archive is abandoned with a give-up warning. Unix platforms are unaffected

## Stats File (`--stats-file`, experimental)

`--stats-file <path>` atomically writes a JSON statistics snapshot to a literal path after each **rotation** or **compression completion** (success or failure). There is no startup write, no periodic timer, no signal trigger, and no network endpoint.

```json
{
  "version": 1,
  "timestamp": "2026-12-19T08:30:00Z",
  "bytes_written": 104857600,
  "rotations": 12,
  "compress_success": 11,
  "compress_failed": 1,
  "compress_pending": 2,
  "current_file": "/var/log/myapp/app-2026-12-19.log"
}
```

| Field              | Meaning                                                                                                                          |
| ------------------ | -------------------------------------------------------------------------------------------------------------------------------- |
| `version`          | Contract version, currently 1; incremented when fields are appended                                                               |
| `timestamp`        | Snapshot generation time, UTC RFC3339 with second precision (independent of `--local-time`)                                       |
| `bytes_written`    | Bytes accepted since process start, including bytes still in the write buffer (reset on restart)                                  |
| `rotations`        | Rotations completed since process start                                                                                           |
| `compress_success` | Successful compressions since process start (direct + backlog compensation)                                                       |
| `compress_failed`  | Failed compression attempts since process start (each failed attempt counts, including the final one at the attempt limit)        |
| `compress_pending` | Archives awaiting compensation as of the most recent archive scan — a snapshot value that does not decrease as compressions complete between scans |
| `current_file`     | Active file path at snapshot time                                                                                                 |

All counters are process-lifetime scoped; nothing accumulates across processes. Writes go through a `.tmp` file plus an atomic rename; a failed write keeps the previous snapshot and warns once under `--verbose` (`rotatelogs: stats write <path>: <err>`) without affecting the main write path or exit codes.

**Snapshot semantics**:

- The stats file does not exist before the first event — consumers must tolerate its absence
- Snapshot writes are skip-if-busy (at most one in flight): adjacent snapshots may skip intermediate events; the latest snapshot wins
- Fields evolve append-only: parse by field name, ignore unknown fields, and do not gate parsing on the `version` value

**Stability commitment** (quoted verbatim from the technical specification, §6.7):

> `--stats-file` 及其 JSON 契约为**实验性（Experimental）**。承诺：同一主版本内字段只追加、不改名、不改语义、不删除。不承诺：跨主版本的契约延续。若实现后无采用信号，下一主版本允许重新设计契约（validation §6 止损条款）。升级为"稳定"必须同时满足：出现真实采用信号 + 用户显式批准。

English translation: `--stats-file` and its JSON contract are **experimental**. Commitment: within the same major version, fields are only appended — never renamed, never re-semanticized, never removed. Not committed: contract continuity across major versions. If no adoption signal appears after implementation, the next major version may redesign the contract (stop-loss clause). Promotion to "stable" requires both: a real adoption signal and explicit user approval.

## Platform Differences

| Feature               | Linux | macOS | Windows                                               |
| --------------------- | ----- | ----- | ----------------------------------------------------- |
| stdin pipe            | ✅    | ✅    | ✅                                                    |
| SIGHUP force rotation | ✅    | ✅    | ❌ (silently ignored)                                 |
| SIGTERM graceful exit | ✅    | ✅    | ❌ (SIGINT only)                                      |
| symlink               | ✅    | ✅    | ⚠️ (requires privileges, silently skipped on failure) |
| gzip compression      | ✅    | ✅    | ⚠️ (source removal may fail on shared handles; bounded retries can leave duplicate .gz copies — see Compression known limitations) |
| file cleanup          | ✅    | ✅    | ✅                                                    |

## Development

```bash
go test ./... -race     # All tests (race detection); coverage requirement > 80%
go vet ./...            # Static analysis
gofmt -l .              # Format check (should produce no output)

go test ./... -covermode=atomic -coverpkg=./... -coverprofile=cover.out \
  && go tool cover -func=cover.out | tail -1   # Coverage

scripts/smoke/run-all.sh   # Integration smoke tests (real binary + FIFO pipes, smoke-1~9)
scripts/gates/run-all.sh   # Non-functional gates (memory / zero-loss / cross-platform compilation / coverage)
```

Dependency footprint: exactly 4 direct modules (`spf13/cobra`, `spf13/pflag`, `go-playground/validator/v10`, `stretchr/testify`); the `--compress-delay`/`--stats-file` features add zero new dependencies, and the pure-Go codebase cross-compiles with `CGO_ENABLED=0`.

## DeepWiki

- <https://deepwiki.com/shengyanli1982/rotatelogs>
