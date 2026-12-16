# CLI Reference

```text
Usage:
  drifting run        [--session ID] [--parent RUN_ID] [--prefix PFX] [--no-git] [--quiet] -- <cmd...>
  drifting daemon     [--otlp-addr 127.0.0.1:4318] [--session-timeout 2m] [--config PATH]
  drifting tail       [--dir DIR] [--bucket BKT --prefix PFX] [--session ID] [--run ID] [--only all|spans|logs|events]
  drifting ls         [dir|s3://...] [--dir DIR] [--remote] [--session ID]
  drifting show       <run_id|session/run|path|s3://...> | --session ID [--only all|spans|logs|events] [--artifact KEY]
  drifting export     <run_id|session/run|path|s3://...> [--format perfetto] [-o trace.json]
  drifting configure  [--show] [--bucket BKT --region REG] [--local]
  drifting ping       [--socket PATH]
  drifting version
```

---

## `drifting run`

Wrap a command with an ephemeral in-process OTLP/HTTP server, live `stdout`/`stderr` capture, process stats, git metadata & diffs, and automatic S3 replication. Exits with the child process's exact exit code.

```bash
drifting run [flags] -- <command...>
```

| Flag | Default | Description |
|---|---|---|
| `--session ID` | Inherited or command basename | Logical session / conversation ID |
| `--id RUN_ID` | Auto-generated | Explicit run ID |
| `--parent RUN_ID` | Auto-linked | Explicit parent run ID (`none` to disable auto-linking) |
| `--standalone` | `false` | Opt out of `DRIFTING_CONTEXT` inheritance and parent auto-linking |
| `--name NAME` | `""` | Optional display name |
| `--prefix PFX` | From config (`sessions`) | Override S3 key prefix |
| `--dir DIR` | `~/.drifting/sessions` | Local sessions directory |
| `--config PATH` | `~/.drifting/config.yaml` | Config file path |
| `--no-git` | `false` | Skip git metadata and start/end `git diff` capture |
| `--quiet` | `false` | Suppress the `[drifting] saved ...` summary line on stderr |
| `--verbose` | `false` | Show internal replicator/OTLP logs on stderr |

**Environment variables injected into the child process:**

- `OTEL_EXPORTER_OTLP_ENDPOINT` (`http://127.0.0.1:<port>/r/<run_id>`)
- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (`.../v1/traces`)
- `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` (`.../v1/logs`)
- `OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf`
- `DRIFTING_SESSION_ID`, `DRIFTING_RUN_ID`
- `DRIFTING_CONTEXT` (`session=<session_id>,run=<run_id>,depth=<n>`) - inherited automatically by nested `drifting run` sub-agents (and forwardable to remote containers) to link `parent_run_id` with `relation=subagent` without sharing a SQLite file

---

## `drifting daemon`

Run the long-lived OTLP/HTTP + Litestream receiver.

```bash
drifting daemon [--otlp-addr 127.0.0.1:4318] [--session-timeout 2m] [--config PATH] [--log PATH]
```

| Flag | Default | Description |
|---|---|---|
| `--otlp-addr ADDR` | `127.0.0.1:4318` | OTLP/HTTP listen address |
| `--session-timeout DUR` | `2m` | Inactivity timeout before finalizing a run and rolling over |
| `--sessions-dir DIR` | `~/.drifting/sessions` | Local sessions directory |
| `--config PATH` | `~/.drifting/config.yaml` | Config file path |
| `--socket PATH` | `~/.drifting/driftingd.sock` | Unix socket for `drifting ping` |
| `--log PATH` | stderr | Optional log file path |

---

## `drifting show`

Inspect a run in the terminal - metadata, remote/live S3 URIs, indented span tree, chronologically sorted logs, process stats, and captured artifacts.

```bash
drifting show <run_id|session/run|path|s3://...> [--only all|spans|logs|events] [--artifact KEY]
drifting show --session <session_id>             [--only all|spans|logs|events] [--artifact KEY]
```

| Flag | Default | Description |
|---|---|---|
| `--session ID` | `""` | Inspect the latest run in this session |
| `--only MODE` | `all` | Filter sections: `all`, `spans`, `logs`, or `events` |
| `--artifact KEY` | `""` | Print raw artifact payload to stdout (e.g. `git.diff.end`) |
| `--dir DIR` | `~/.drifting/sessions` | Local sessions directory |
| `--region REG` | From config | AWS region override for `s3://` URIs |
| `--endpoint URL` | From config | Custom S3 endpoint for `s3://` URIs (R2/MinIO) |

---

## `drifting ls`

List local or S3 runs with session, run ID, status (including non-zero exit code as `failed(<code>)`), duration, parent lineage, start time, file size, and remote S3 bucket.

```bash
drifting ls [--dir DIR] [--session ID]
drifting ls --remote [--session ID]
drifting ls s3://my-bucket/sessions/ [--session ID]
drifting ls --dir s3://my-bucket/sessions/ [--session ID]
```

---

## `drifting tail`

Stream spans and logs live to the terminal from local SQLite files or directly from S3 (using Litestream `Follow` mode while active and plain `.db` download once finalized).

```bash
drifting tail [--dir DIR] [--bucket BKT --prefix PFX] [--session ID] [--run ID] [--only all|spans|logs|events]
```

| Flag | Default | Description |
|---|---|---|
| `--dir DIR` | `~/.drifting/sessions` | Local directory (or cache directory with `--bucket`) |
| `--bucket BKT` | `""` | S3 bucket to live-sync from |
| `--region REG` | From config | AWS region for S3 |
| `--prefix PFX` | From config (`sessions`) | S3 key prefix |
| `--endpoint URL` | From config | Custom S3 endpoint (R2/MinIO) |
| `--session ID` | `""` | Filter to one session |
| `--run ID` | `""` | Filter to one run |
| `--only MODE` | `all` | Filter stream: `all`, `spans`, `logs`, or `events` |
| `--interval DUR` | `500ms` | SQLite poll interval |
| `--no-color` | `false` | Disable ANSI colors |

---

## `drifting export`

Export a run to Chrome Trace / Perfetto JSON (load at [ui.perfetto.dev](https://ui.perfetto.dev)). Accepts run IDs, `<session>/<run>`, local `.db`/directory paths, or `s3://...` URIs.

```bash
drifting export <run_id|session/run|path|s3://...> [--format perfetto] [-o trace.json]
```

---

## `drifting configure`

Interactively set up `~/.drifting/config.yaml` or inspect effective configuration.

```bash
drifting configure                                                # interactive wizard
drifting configure show                                           # print effective config
drifting configure --bucket my-bucket --region us-east-1          # non-interactive S3 setup
drifting configure --local                                        # switch to local-only mode
```

---

## `drifting ping` & `drifting version`

```bash
drifting ping [--socket PATH]   # check running daemon status and active run count
drifting version                # print binary version
```
