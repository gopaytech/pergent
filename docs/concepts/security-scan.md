# Security scan

`pergent scan` runs one security audit of a whole repository at one commit, and sends the result as a JSON **envelope** with a SARIF 2.1.0 log inside. pergent.sh starts it as a Kubernetes Job in the `pergent-security` image. It is not a review: there is no diff, no comment and no verdict.

What a scan does, in order:

1. Gets the source: it downloads it from pergent.sh, or uses a local clone.
2. Checks the skill: its `pergent-scan.yaml`, its entry file (the agent prompt) and, for a `cloudflare-findings` skill, its `report-schema.json`.
3. Deletes every instruction file (`AGENTS.md`, `CLAUDE.md`, `CONTEXT.md`, the root's too), every symlink that leaves the folder or points to a denied file, and every file the read rules deny (`*.env`, `*.pem`, `*.key`, `*.tfvars`). The model reads the whole tree, so a nested `AGENTS.md` would be an injection path.
4. Writes the prior run for the skill to read: the state of the scan it builds on (the last complete scan for a Fresh scan, the chosen scan for a Continue scan) and the dismissed findings. See [The prior file](#the-prior-file).
5. Runs opencode **once**, with no retry: a retry would start a 3-hour audit again. When the model ends its turn without writing `findings.json`, pergent asks it once more, in the same session. See [When findings.json is missing](#when-findingsjson-is-missing).
6. Converts the skill's output files to SARIF, decides the status and delivers the envelope.

```bash
pergent scan \
  --repo-path /work/src \
  --source-url https://pergent.example.com/security-scans/42/source \
  --head 9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b \
  --prior /in/prior.json \
  --result-url https://pergent.example.com/security-scans/42/result
```

stdout carries only the envelope, and only with `--result -`. All logs go to stderr. They are redacted and hold no model text.

## Inputs

| Input | Rule |
|---|---|
| `--repo-path` | Required. With `--source-url`: an existing **empty** folder that pergent fills. Without it: the top of a local git clone (for local use and tests). |
| `--source-url` / `$PERGENT_SCAN_SOURCE_URL` | pergent.sh's `/security-scans/{id}/source`. Needs `--head` and `PERGENT_RESULT_TOKEN`. |
| `--head` | A full lowercase commit SHA. Required with `--source-url`. Without it, the clone's `HEAD` must equal it when it is set, and pergent reads `HEAD` when it is not. Either way it is the envelope's `commit`. |
| `--skill` | The skill folder. Default `/opt/pergent/security-skills/security-audit`. Trusted, must be outside `--repo-path`. |
| `--prior` / `$PERGENT_SCAN_PRIOR` | Optional JSON file, trusted, outside `--repo-path`, at most 800 KiB. pergent follows its links first (a Kubernetes Secret item is a link, `prior.json -> ..data/prior.json`): the real path must be outside `--repo-path` and a regular file. A file that can't be read or is malformed is a warning: the scan runs with no prior. See [The prior file](#the-prior-file) for its shape and the `continue` key. |
| `--categories` / `$PERGENT_SCAN_CATEGORIES` | Optional. A comma list of category keys (see [Categories](#categories)). Empty or not set is a full scan. An unknown key, `other`, a key in another case, a duplicate or an empty item is a usage error. A skill whose output format is not `cloudflare-findings` can not use it: the scan fails at setup with exit 3 and the cause `categories need the security-audit skill`. A flag that is set wins over the variable. |
| `--context-limit` / `$PERGENT_CONTEXT_LIMIT` | Optional. The model's context window in tokens, for a model opencode has no limits for. Empty or 0 means not set. Set both limits, or neither: when only one is set, pergent writes the other as 0, and opencode then ignores its own value for it. A negative value or text is a usage error. A flag that is not 0 wins over the variable. |
| `--output-limit` / `$PERGENT_OUTPUT_LIMIT` | Optional. The most tokens one reply may use, thinking included. Same rules as `--context-limit`. |
| `--compaction` / `$PERGENT_COMPACTION` | Optional, off by default. When the context is full, opencode writes a summary and the scan continues. When a summary fails, the scan is `failed`, or `partial` when it already wrote a valid report. For a model opencode does not know, set both `--context-limit` and `--output-limit`, or it compacts only after the provider refuses a prompt. `true` or `false`; other text is a usage error. A flag that is passed wins over the variable. |
| `--max-turns` | The main agent's step limit, 5 to 1000. Default: the manifest's `steps.main`. |
| `--max-subagent-turns` | Each sub-agent's step limit, 5 to 300. Default: the manifest's `steps.subagent`. |
| `--timeout` | 10m to 6h, default 3h. The download counts against it. Give the Job a deadline of at least `--timeout` + 3 minutes. |
| `--result` / `--result-url` | As in `pergent agent`: a file (or `-` for stdout), or a URL that gets a POST with `PERGENT_RESULT_TOKEN` as the bearer token. At least one is required. A `--result` file inside `--repo-path` is refused. |
| `PERGENT_SCAN_UPDATE_URL` | Optional, and there is no flag for it. A URL that gets the findings while the scan still runs, as a POST with `PERGENT_RESULT_TOKEN` as the bearer token. Without that token it is a usage error (exit 2). Empty means off. See [Early updates](#early-updates). |
| `OPENCODE_PROVIDER`, `OPENCODE_MODEL` | Required. `OPENCODE_API_KEY`, `OPENCODE_BASE_URL` and `OPENCODE_NPM` work as for a review. |
| `PERGENT_TOKEN_BUDGET` | Optional positive whole number. See [Usage and the token budget](#usage-and-the-token-budget). Empty means no budget. `0`, a negative number or text is a usage error. |
| `PERGENT_SCAN_KEEP_PROXY` | `true` keeps `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY`, `NO_PROXY` (both cases) and `NODE_USE_ENV_PROXY` in opencode's environment. Any other value drops them. |

`$HOME` and `$XDG_CONFIG_HOME` inside `--repo-path` are a usage error too, since opencode reads its global config from there.

Exit codes: 0 the envelope was delivered (any `status`, also after a signal), 2 usage error (a `failed` envelope is still sent when a target is known), 3 no scan was possible (a `failed` envelope was delivered), 4 delivery failed.

## What the agent can do

The scan writes its own `opencode.json`. Every agent gets the review's read-only block (see [Agent sandbox](sandbox.md)), and the agents the manifest's `tools` name get more:

| Manifest tool | opencode action | Where |
|---|---|---|
| `bash` | `shell` | Any command. |
| `write` | `edit` | Only inside the output folder, `$TMPDIR/pergent-scan-*/out`. Every other path is denied. |
| `task` | `subagent` | The main agent may start `general` and `explore`, and no other agent. |

The sub-agents `general` and `explore` get the same block as the main agent, their own step limit, and `subagent: deny`, so they can't start more agents. The skill folder is readable. The top-level permission stays the read-only block, so opencode's hidden agents (title, summary, compaction) get no shell.

Each sub-agent's step limit is opencode's own: opencode stops the sub-agent, and pergent can't see that it did. pergent only sees the main agent's step limit (`step limit reached`).

**The network is the real guard.** A model with a shell can read what the process can read, also outside the folder: `/proc/<pid>/environ` holds opencode's environment, with the model key in it. The permissions above keep the model's tools on task; they do not keep a secret from it. Run the Job with a network policy that lets it reach only the model's endpoint and pergent.sh. pergent removes `PERGENT_RESULT_TOKEN`, `PERGENT_SCAN_UPDATE_URL`, `GITHUB_TOKEN` and `GITLAB_TOKEN` from opencode's environment, and the proxy variables unless `PERGENT_SCAN_KEEP_PROXY=true`.

## How the source arrives

With `--source-url`, pergent GETs the URL with `Authorization: Bearer $PERGENT_RESULT_TOKEN` and follows no redirect. The answer is a `.tar.gz` of the repository at `--head`, in the GitLab archive or GitHub tarball layout (one top folder). pergent strips the top folder and unpacks the rest into `--repo-path`. A connection error or a 5xx is tried again, up to 3 tries (after 2 s and 4 s); a 4xx is final.

So the scan pod holds no git token and runs no git: there is no `.git` folder (pergent refuses an archive with one), and the skill gets the commit in its task line (`Source commit: <sha>.`). **Git LFS files and submodules are not in the archive**: an LFS file is at most its small pointer file, and a submodule's files are missing.

The archive is treated as hostile. The limits are 200,000 files, 2 GiB unpacked and 500 MiB downloaded, so `--repo-path` needs room for 2 GiB of files plus folder overhead: give the pod more than 2 GiB of disk. Files get mode `0644`, or `0755` when any execute bit is set; folders `0755`; no owner, time or setuid bit is kept. pergent refuses the whole archive on the first entry that breaks a rule, with one of these fixed causes:

| Cause | When |
|---|---|
| `not a gzip tar archive` | The body is not a gzip tar stream, or it is broken. |
| `not one top folder` | No top folder, a file at the top, or a second top folder. |
| `an absolute path` | An entry name starts with `/`. |
| `a path with ..` | An entry name has a `..` part. |
| `a link that leaves the folder` | A symlink whose target is outside the folder. |
| `a hard link` | Any hard link. |
| `a device file or FIFO` | A character or block device, or a FIFO. |
| `an entry type pergent does not take` | Any other entry type. |
| `a path twice` | Two entries with the same path. |
| `more than 200000 files` | Files, folders and links together. |
| `more than 2 GiB unpacked` | File bytes and link targets together. |
| `more than 500 MiB downloaded` | The bytes read from pergent.sh. |
| `a file could not be written` | The disk is full, or another write to the folder failed. |
| `a .git path` | A path part, or a part of a link target, is `.git` in any case. The cleanup of instruction files skips `.git` folders, ripgrep would follow the ignore rules of a top `.git`, and git would run with its config. |

## Categories

A scan can cover only some attack classes. `--categories` takes these keys. The table lists them in key order, with what a scoped run audits.

| Key | The scoped run audits |
|---|---|
| `injection` | `ATTACK-CLASSES.md#Injection` |
| `access-control` | `ATTACK-CLASSES.md#Access control` |
| `resource-file` | `ATTACK-CLASSES.md#Resource and file handling` |
| `crypto-secrets` | `ATTACK-CLASSES.md#Cryptography and secrets` |
| `business-logic` | `ATTACK-CLASSES.md#Business logic` |
| `feature-abuse` | `ATTACK-CLASSES.md#Feature abuse and data leakage` |
| `chained` | `ATTACK-CLASSES.md#Chained vulnerabilities and trust boundaries` |
| `obvious` | `ATTACK-CLASSES.md#Obvious things` |
| `web-auth` | every `WEB-PROTOCOL-AND-AUTH.md` block |
| `client-side` | every `CLIENT-SIDE.md` block |
| `cloud-deployment` | every `CLOUD-AND-DEPLOYMENT.md` block |
| `supply-chain` | every `SUPPLY-CHAIN-AND-RELEASE.md` block |
| `ai-llm` | every `AI-AND-LLM.md` block |
| `data-isolation` | every `DATA-ISOLATION-AND-LIFECYCLE.md` block |
| `protocols-rpc` | every `PROTOCOLS-RPC-AND-MESSAGING.md` block |
| `resource-exhaustion` | every `RESOURCE-EXHAUSTION-AND-AVAILABILITY.md` block |
| `memory-safety` | every `MEMORY-SAFETY-AND-BINARY.md` block |
| `desktop-mobile` | every `DESKTOP-MOBILE-AND-LOCAL-IPC.md` block |

- A scoped run seeds ledger units only for these blocks and records every other unit as `out_of_scope`, never as `covered`.
- `coverage.planned` then counts the in-scope units only.
- The keys are a contract with pergent.sh: the same 18, in the same order. `other` is not a key.

## The prior file

`--prior` is one JSON file:

```json
{
  "state": { "findings.json": "...", "coverage-ledger.json": "..." },
  "dismissed": [],
  "continue": { "skill_commit": "<40 hex>", "changed_files": ["cmd/main.go"] }
}
```

`continue` is optional. `null` is the same as no key. Any other key inside `continue` is a decode error: pergent drops the whole prior with a warning. `changed_files` that is `null` or missing means unknown. `[]` means nothing changed.

| Case | What pergent writes | Skip line in the task | `continue_ignored` |
|---|---|---|---|
| No `continue` key | The state files and the dismissals, as for a Fresh scan. | No | `""` |
| Same skill commit, `changed_files` is a list, and the prior state has `coverage-ledger.json` | The state files, the dismissals and `changed-files.txt`. | Yes | `""` |
| Same skill commit, `changed_files` is `null` | The state files and the dismissals. No `changed-files.txt`. | No | `""` |
| The skill commit is not the manifest's commit | The findings and the dismissals. No `coverage-ledger.json`, no `changed-files.txt`. | No | `the skill changed` |

The skill commit is the same only when it is byte for byte the manifest's `commit`. An empty or missing `skill_commit` is not the same.

The skip line tells the skill when it may keep a prior covered unit. The unit stays covered only when none of its prior `reviewed_paths` is a changed path or a folder that holds one. A changed path that is a new file in the unit's area, and that no prior unit reviewed, also makes the unit current work. A kept unit is marked `prior_covered_same_source`. It keeps only its source-method checks, because a `local` check needs an artifact that the new run owns. Every other prior covered unit, and one with no source check, is current work.

`changed-files.txt` is in the prior folder, beside `run-1`. Each path is on its own line, ends with `\n`, in the given order. The file mode is 0600.

A changed path is valid when it is not empty, has no leading or trailing `/`, has no `.`, `..` or empty part (split on `/`, so `./a`, `a//b` and `a/` are not valid), and has no `\`, NUL, CR or LF. One invalid path makes the whole list unknown. pergent writes a log line with the index of the path, never the path, and the scan goes on: it is never an error.

A scan of an image older than v0.15.0 refuses the `continue` key. So pergent.sh leaves it out of a Fresh prior.

## The envelope

```json
{
  "kind": "security",
  "status": "complete",
  "reason": "",
  "commit": "<full sha>",
  "skill": { "name": "security-audit", "commit": "<the skill's pinned commit>" },
  "usage": { "source": "stats", "sessions": 1, "subagents": 12, "steps": 840,
             "tokens": { "input": 0, "output": 0, "reasoning": 0, "cache_read": 0, "cache_write": 0 },
             "models": [ { "provider": "anthropic", "model": "m", "steps": 840, "tokens": { "...": "the same 5 keys" } } ] },
  "coverage": { "done": 48, "planned": 48 },
  "categories": [],
  "continue_ignored": "",
  "compaction": { "count": 1, "unread": false },
  "state": { "findings.json": "...", "coverage-ledger.json": "..." },
  "sarif": { "$schema": "...", "version": "2.1.0", "runs": [ { "tool": { "driver": { "name": "security-audit", "version": "<the skill's pinned commit>" } }, "results": [] } ] }
}
```

| Field | Rule |
|---|---|
| `commit` | Always set: `--head`, or the clone's `HEAD`. |
| `skill`, `sarif.runs[0].tool.driver` | The manifest's `name` and its pinned `commit`. |
| `status`, `reason` | See [Status](#status). `reason` is `""` for `complete`, else one or more fixed texts joined by `; `. |
| `usage` | See [Usage and the token budget](#usage-and-the-token-budget). |
| `coverage` | From `coverage-ledger.json`: `planned` counts the units that are not `not_applicable` or `out_of_scope`, `done` the units that are `covered` or `candidate`. Both 0 when the ledger is missing or bad. A scan stopped early still reports it. |
| `categories` | The category keys the run used, in key order. `[]` for a full scan. On every envelope, also a `failed` one. |
| `continue_ignored` | `the skill changed` when the prior's `continue` key was not used, else `""`. On every envelope. |
| `compaction` | Only with `--compaction` on; no key when it is off. `count` is how many times opencode replaced a full context of the main session with a summary. `unread` is `true` when pergent could not read the session, so `count` can be too low. A scan that never started opencode, or whose run named no session, has `{"count": 0, "unread": false}`. It never changes `status`. See [Compactions](#compactions). |
| `state` | Each `state` file of the manifest found in the output folder: a regular file (a link is left out), valid UTF-8, at most 512 KiB, and at most 512 KiB together (later files in manifest order are left out first). pergent.sh passes it back in the next prior. |
| `sarif` | Always one valid run, also for `failed`. At most 8 MiB and 5000 results: past either, results are cut from the lowest severity and `status` becomes `partial`. |

The whole envelope is at most 12 MiB. Every string in it is redacted first.

## Status

Decided in this order. The texts are exact.

| Condition | `status` | `reason` |
|---|---|---|
| A signal came before opencode ran (during the download or the setup) | `partial` | `cancelled` (no results) |
| The download failed or did not answer 200 | `failed` | `the source could not be downloaded` |
| The archive broke an unpack rule or limit | `failed` | `the source archive was refused: <cause>` |
| Another failure before opencode ran | `failed` | `the scan could not start: <cause>` |
| The SARIF pergent built fails the SARIF schema | `failed` | `the SARIF did not pass the schema check` |
| A stop: budget, step limit, time limit, signal | `partial` | `token budget reached`, `step limit reached`, `time limit reached` or `cancelled` |
| The scan has not ended. Only an [early update](#early-updates) has this. | `partial` | `the scan is still running` |
| opencode stopped because replies were cut at the max output, `findings.json` valid | `partial` | `the model's replies were cut at the max output: set Max output on the model entry` |
| opencode stopped because replies were cut at the max output, `findings.json` missing or bad | `failed` | the same |
| opencode failed on its own, `findings.json` valid | `partial` | `the model run failed: <kind>` |
| opencode failed on its own, `findings.json` missing or bad | `failed` | the same |
| The run completed, `findings.json` missing (also after the follow-up) or bad | `failed` | `findings.json is missing` or `findings.json did not pass the skill's schema check` |
| `findings.json` is missing or bad at the end, but pergent read a valid version of it for an [early update](#early-updates) | `partial`, also when a row above says `failed` | The reason from the row above, then `the findings are from an earlier update` |
| The run completed, `run_status` is not `complete` | `partial` | `the skill did not mark the run complete`, plus `: <incomplete_reason>` when it matches `^[a-z0-9_]{1,64}$` |
| The SARIF was cut to fit (bytes or count) | `partial` | `the SARIF was cut to fit the size limit` |
| `findings.json` was written only after the [follow-up](#when-findingsjson-is-missing) | `partial` | `the report was written only after a follow-up message` |
| Otherwise | `complete` | `""` |

The causes of a scan that could not start: `the inputs are not valid` (a usage error), `the skill is not usable` (the manifest, the entry file or the report schema), `the checkout is not usable`, `the checkout could not be cleaned` (an instruction or denied file could not be deleted), `opencode is not usable` (the version check), `the work folder could not be made` and `the opencode config could not be made`. The log line before the envelope has the detail.

With [early updates](#early-updates) on, pergent keeps the last valid version of `findings.json` that it read. When the file is missing or bad at the end, pergent uses the findings, coverage and state files of that version. This also holds after a stop or a failure of opencode, and when the server did not take the update. For example, the reason is then `findings.json did not pass the skill's schema check; the findings are from an earlier update`.

A `partial` with no valid `findings.json`, now or earlier, has no results, but `coverage` and `state` still hold what exists. A failed or partial scan is never `complete`.

## When findings.json is missing

A model can end its turn before it writes the report: it stops on its own at step 27 of 600, and `findings.json` is not there. Then pergent sends the model **one** more message, the follow-up:

> You stopped before you wrote the report. Write your findings now to `<output folder>/findings.json`, in the format the skill's report-schema.json asks for. If you found nothing, write an empty list: []. Do not start the audit again.

The follow-up is a new message in the same opencode session, not a new audit. It uses the same data folder, config, agent, tools and environment, so the model still has what it read and wrote. pergent passes `--continue`, and stops opencode when its output names another session. opencode starts a new session when it finds none to continue, and a new session knows nothing of the audit.

pergent sends it only when all of these are true:

| Rule | Why |
|---|---|
| The run ended on its own. A time limit, step limit, signal, token budget or failure sends nothing. | Those stops have their own status. |
| `findings.json` is missing by the converter's own rule: not there, a link, a FIFO, a folder or too big. | A file that is there but fails the schema is the model's answer. It is not asked again. |
| The skill's format is `cloudflare-findings`. | The message names `report-schema.json`. |
| pergent knows the session, the token budget is not reached, and at least 1 minute of `--timeout` is left. | |

A model that wrote an early `findings.json` and then stops gets no follow-up, because the file is there. If the file is valid and the run is not marked complete, the scan is `partial`, `the skill did not mark the run complete`. If the file is not valid, the scan is `failed`, or `partial` when pergent read a valid version earlier (see [Status](#status)).

The follow-up gets the time left of `--timeout`, and the steps left: the step limit less the steps used, at least 20, never more than the step limit. There is never a second follow-up. The log shows `scan: findings.json is missing after step N; asking the model once more`, and `scan: findings.json written after the follow-up` when the file is there after it.

A report written after the follow-up is never `complete`, even when the skill marked the run complete. The model may have lost track of what it found, so an empty list then is not a clean scan. Its findings are kept, the status is `partial`, and the reason adds `the report was written only after a follow-up message`. When the follow-up does not end on its own:

| The follow-up | `status`, `reason` |
|---|---|
| Is stopped by a signal or the token budget | `partial`, `cancelled` or `token budget reached` |
| Fails or times out, and `findings.json` is there now | `partial`, by the stop table above, plus the follow-up reason |
| Fails or times out, and `findings.json` is still missing | `failed`, `findings.json is missing`, as without a follow-up. It is `partial` when pergent read a valid version earlier (see [Status](#status)). |

`usage` counts both runs. The `opencode stats` read after the run covers both, since they share the data folder. The main session's count adds both runs, and so does the token budget.

## Early updates

A scan can take hours. With `PERGENT_SCAN_UPDATE_URL` set, pergent sends the findings while opencode still runs.

**The model decides when.** The task line of `security-audit` tells it that it may write `findings.json` before the audit is done, and update it as often as it wants. Every scan has this text, also when the variable is empty. pergent never asks for an early version.

**pergent checks every 30 seconds.** It reads `findings.json` with the same rules as at the end, and sends each new valid version once. When the model writes 2 versions between 2 checks, only the last one is sent. A version that is not valid yet is not sent, and the log says so once. Two checks never run at the same time. The checks go on during a [follow-up](#when-findingsjson-is-missing).

An update is one POST with a limit of 30 seconds. It has no retry of its own. The answer decides what happens next:

| Answer | What pergent does |
|---|---|
| 2xx | This version is sent. |
| 401, 404, 405, 409 | It sends no more updates in this scan. |
| 413, 422 | It skips this version, and sends the next one. |
| Any other answer, or none | It tries again at the next check, if the file still has this version. A newer valid version is sent instead. |

An update is the same [envelope](#the-envelope) as the final result, with the same redaction and size limits. Its `status` is `partial` and its `reason` starts with `the scan is still running`. When the SARIF was cut, `; the SARIF was cut to fit the size limit` comes after it. The update holds the findings, the coverage, the state files and the tokens used so far. With `--compaction` on, `compaction` is `{"count": 0, "unread": true}`, because pergent reads the session only at the end.

An update never changes the exit code or how the final result is delivered. When opencode ends, pergent cancels a post that is under way, and waits only for a read of the file that has started.

**Only a `cloudflare-findings` skill sends updates.** Such a skill marks its run complete in `run-metadata.json`, so an early file alone never makes a scan `complete`. A `sarif` skill has no such mark, and pergent takes any valid file as a complete run. An early file could then make a scan that stopped too soon look complete.

**When the variable is empty**, pergent reads no findings during the scan and sends nothing early, although the task line says that each valid version is reported right away. The findings come with the final result. If `findings.json` is broken at the end, there is no earlier version to use. A model that wrote an early file and then stops gets no follow-up, as with the variable set.

## SARIF results

The `cloudflare-findings` converter makes one result per `confirmed` or `needs_validation` record of `findings.json`. A `rejected` record is not a result. The first record of a fingerprint wins.

| SARIF | From |
|---|---|
| `fingerprints["security-audit/v1"]` | `fingerprint` |
| `ruleId` | The `attack_class` of the first ledger unit (by `coverage_id`) whose `result_fingerprints` holds the fingerprint, else `security-audit`. It is not a CWE. `driver.rules` has one entry per `ruleId`, with the tags `security` and the `ruleId`. |
| `level`, `properties.severity`, `properties.security-severity` | `confirmed`, by `severity.overall_severity`: critical is `error`, `critical`, `"9.5"`; high is `error`, `high`, `"8.0"`; medium is `warning`, `medium`, `"5.5"`; low is `note`, `low`, `"3.0"`; informational is `note`, `low`, `"1.0"`. `needs_validation` is `warning` with no severity keys. |
| `properties.needs_validation` | `true` for `needs_validation`, else absent. |
| `message.text` | `title` |
| `properties.description`, `exploit_scenario`, `fix`, `confidence` | `description`; `execution.attacker_perspective`, a blank line, `execution.observed_result`; `remediation.strategy` (the `validation_plan` texts for `needs_validation`); `confidence.score`. |
| `locations[0]` | The trace's `sink` entry, else its last entry, else the first `evidence`: `uri` the file with `uriBaseId` `%SRCROOT%`, and `region.startLine`. A file that is absolute, holds `..` or a backslash gets no location, and the result stays. |

Every output file is read as hostile: a link or a FIFO in its place is read as missing, never followed.

## Usage and the token budget

`opencode run` prints the main session only, so pergent also reads `opencode stats` from the run's data folder, which counts the sub-agents too. It reads it every 30 seconds while opencode runs (each read at most 20 seconds, never two at once) and once more after the run (at most 60 seconds, or 5 seconds after a signal).

| `usage.source` | Meaning |
|---|---|
| `stats` | The last read after the run worked. |
| `stats_poll` | That read failed: the numbers are from the last read during the run. |
| `stream` | No read worked: the main session only, sub-agents missing. |

Each token count is never lower than the main session's own count. A failing read is logged once. With a [follow-up](#when-findingsjson-is-missing), every number counts both runs.

`PERGENT_TOKEN_BUDGET` is a limit on the 5-part total (input + output + reasoning + cache read + cache write). After each read pergent takes the higher of the stats total and the main session's total, and stops opencode when it reaches the budget: the status is `partial`, `token budget reached`. The check runs when a read ends, not on each model step. A read starts every 30 seconds and can take 20 seconds, so a scan can go past the budget by what it uses in about 50 seconds.

### Compactions

With `--compaction`, pergent reads the session once after the last run, the follow-up included. Both runs share one session, so each summary counts once. The read stops after 15 seconds, and then waits at most 10 more for opencode to end. `--timeout` does not stop it. If it fails, pergent logs `warning: could not check if the context was compacted` with the reason and sets `unread`. The status stays the same.

- **Tokens.** `opencode stats` does not count the tokens of a summary, and neither does the main session's count. pergent adds them to `usage.tokens` and to the row of the scan's model in `usage.models`, for every `usage.source`. Without a row for that model, it adds one with 0 steps. With no rows at all, only `usage.tokens` changes.
- **Budget.** pergent reads the session after opencode ends, so the token budget does not count the summaries.
- **Sub-agents.** Only the main session is read. A summary in a sub-agent's session is not in `count`, and its tokens are not in `usage`.
- **A failed summary.** When a summary fails after the provider refused a prompt as too long, opencode reports only the refusal. pergent takes the summary's own error from the session, so `<kind>` in the `reason` is the same as for an error that opencode shows. A used-up quota gives `the model run failed: opencode_error`.

## Signals

SIGTERM or SIGINT stops opencode. The envelope is still sent: `partial`, `cancelled`, with the findings the run wrote so far, the last usage (5 seconds for the last stats read, then the last poll) and a short delivery (one quick retry within 20 seconds). A signal during the download or the setup also ends the scan `partial`, `cancelled`, with no results; it is not a failure. The exit code is 0 when the envelope was delivered.

The worst case from the signal to the end is about 35 seconds: up to 10 seconds for opencode to stop, 5 seconds for the stats read and 20 seconds for the delivery. With `--compaction`, a signal skips the read of the session, or stops one that has started. That takes at most 10 seconds plus the delivery, so the worst case stays the same. So the Job's grace period (`terminationGracePeriodSeconds`) must be at least 60 seconds, which pergent.sh uses. The default 30 seconds is too short.

## The image

A scan runs in `ghcr.io/gopaytech/pergent-security`, a second target of the Dockerfile (`--target security`). It has the same tags as the `pergent` review image. The `pergent` image is not changed.

Inside:

- `pergent`, `opencode` (the same pinned version as the review image), `git`, `ripgrep` and `node`, which the skill's validators need.
- No `curl` and no `wget`. The build fails if either is there.
- The Cloudflare `security-audit` skill, at one commit, in `/opt/pergent/security-skills/security-audit`. It has the skill's MIT `LICENSE` and our `pergent-scan.yaml`. The commit is a build argument (`SECURITY_AUDIT_COMMIT`), and a test checks that it equals the manifest's `commit`.
- Root owns the skill folder and no file in it is writable by group or other. The model has a shell, so the user the scan runs as must not be able to change the skill. The build checks this. pergent also reads the manifest, the entry file and `report-schema.json` once, before the model starts, and never again. This matters in an actor, which runs as root.

`pergent scan --check-skill <folder>` is the build's last check of the skill. It stands alone (no other flag). It exits 0 when the folder has a valid `pergent-scan.yaml`, an entry file, a `report-schema.json` that compiles, a `LICENSE` that is a regular file, and the SARIF schema compiles. For a `cloudflare-findings` skill it also checks pergent's own sample record (one `confirmed` record in the skill's record shape, built into pergent): it must pass the skill's `report-schema.json` and the converter must make the expected SARIF result of it, and the `rejected` record a dismissal writes must pass the schema too. So a skill whose records changed shape fails the image build, not every scan. Otherwise it exits 1 and says why.

A new version of the skill is a new pergent release: change the commit in the Dockerfile and in `pergent-scan.yaml` together, and read the skill's changes first.
