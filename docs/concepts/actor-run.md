# Actor run

`pergent actor-run` runs a pergent.sh review or scan inside an Agent Substrate actor. An actor has no environment variables and no command line of its own. So `actor-run` asks pergent.sh for everything it needs, runs the same `pergent agent` or `pergent scan` command that a Kubernetes Job runs, and reports back.

## Flags

| Flag | Rule |
|---|---|
| `--base-url` | Required. The pergent.sh address. It must be an http or https URL with a host and no user name or password. |
| `--name-file` | Required. A file that holds the actor name. The name is read and trimmed. An empty or missing file is a usage error. |

`PERGENT_RESULT_TOKEN` must be set. `actor-run` sends it as `Authorization: Bearer $PERGENT_RESULT_TOKEN` on every call.

## What it does

1. Gets the bundle from pergent.sh.
2. Checks every path in the bundle, then writes the files and the downloads.
3. Runs the checkout script, when the bundle has one. Then it posts the `checkout` status and waits the number of seconds the server answers with.
4. Runs `pergent` itself with the bundle `args`. The first arg is the subcommand, `agent` or `scan`. The output goes to stderr and to the log tail.
5. Posts the `exit` status and exits with the same code.

The process environment wins over the bundle `env`. A variable that is already set is not changed by the bundle.

## Protocol

| Call | Body | Answer |
|---|---|---|
| `GET {base}/actors/{name}/bundle` | none | JSON with `version: 1`, `args`, `env`, `files[{path, mode, data}]` (data is base64), `downloads[{url, path}]` and `checkout{script, env, dir}` or `null` |
| `POST {base}/actors/{name}/status` | `{step, exit_code, log_tail}` | `{wait_seconds}` |

- The bundle call answers 409 while the bundle is not ready. `actor-run` tries again every 2 seconds, for up to 60 seconds.
- Any other answer than 200, or a `version` other than 1, ends the run.
- `step` is `bundle`, `checkout` or `exit`.
- `log_tail` is the last 32768 bytes of that step's output.
- A download `url` is a path on the server, or a full URL on the same host. Any other host is refused, so the token never leaves the server.
- A status post that fails never changes the exit code. It is tried again 3 times, then logged.

## Exit codes

| Code | Meaning |
|---|---|
| the inner code | The exit code of `pergent agent` or `pergent scan`, or of the checkout script when it fails. |
| 2 | Usage error: a bad flag, a bad name file, or no `PERGENT_RESULT_TOKEN`. Nothing is posted. |
| 70 | Setup failed. If the bundle cannot be fetched, a path is not allowed, a file cannot be written, or the checkout script cannot start, the `bundle` status is posted with code 70. If the inner command cannot start, the `exit` status is posted with code 70. |
| 1 | The inner command was stopped by a signal. The `exit` status carries the real negative code. |

## Secrets

`actor-run` holds no secret. The value of `PERGENT_RESULT_TOKEN` and the other token values in the actor are placeholders. The egress gateway replaces them with the real values on the way out. Logs and statuses never show the token.
