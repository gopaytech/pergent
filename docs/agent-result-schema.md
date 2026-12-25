# Agent result schema (version 1)

`pergent agent` reviews a checkout and delivers one JSON document: the **result**. This page describes that document, the error codes, the exit codes and how HTTP delivery treats the receiver's replies. For the command itself, see [Agent mode](concepts/agent-mode.md) in the README.

A failed review is still a result. A review that could not run at all is an **error result** with the same envelope.

## Completed result

`status: "completed"` means a review ran, including one where every skill failed. Look at each skill's `verdict`, never only at `status`.

```json
{
  "schema_version": 1,
  "status": "completed",
  "pergent_version": "0.1.0",
  "base": "4f1c2a9e8b7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b",
  "head": "9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b",
  "started_at": "2026-10-29T10:00:00Z",
  "finished_at": "2026-10-29T10:01:24Z",
  "budget_seconds": 600,
  "skills": [
    {
      "name": "code-review",
      "verdict": "has_blocking_issues",
      "confidence": 4,
      "confidence_reason": "The handler's callers are outside this change and were not read.",
      "findings": [
        {
          "id": "a1b2c3",
          "fingerprint": "a1b2c3d4e5f6",
          "file": "api/handler.go",
          "line": 42,
          "severity": "blocking",
          "title": "Request body is used before validation",
          "explanation": "handleCreate passes req.Name to db.Exec without calling validate(req), so an empty or oversized name reaches the query.",
          "suggested_fix": "Call validate(req) right after decoding the body and return a 400 on error."
        },
        {
          "id": "d4e5f6",
          "fingerprint": "d4e5f6a7b8c9",
          "file": "api/handler.go",
          "severity": "suggestion",
          "title": "Error from json.Encoder is ignored",
          "explanation": "The response encoding error is dropped, so a failed write goes unnoticed."
        }
      ],
      "summaries": [
        {
          "batch": 1,
          "text": "Checked the handler and its tests in api/: the new query is parameterised, but the request body is not validated."
        }
      ],
      "checks": [
        {
          "batch": 1,
          "dropped": 0,
          "findings": 2,
          "checks": [
            {
              "section": "Input handling",
              "name": "Request body is validated",
              "status": "fail",
              "detail": "api/handler.go:42 uses req.Name without validate(req)"
            },
            {
              "section": "Input handling",
              "name": "Query is parameterised",
              "status": "pass",
              "detail": "db.Exec(\"INSERT ... VALUES ($1)\", req.Name)"
            }
          ]
        }
      ],
      "files": {
        "reviewed": ["api/handler.go", "api/handler_test.go"],
        "skipped": [
          { "path": "go.sum", "rule": "lockfile" }
        ],
        "not_reviewed": []
      },
      "failures": [],
      "notes": [],
      "batches": 1,
      "batches_finished": 1,
      "duration_seconds": 84.2,
      "tokens": { "input": 52310, "output": 1840, "reasoning": 0, "cache_read": 41200, "cache_write": 3100 }
    },
    {
      "name": "security-review",
      "verdict": "failed",
      "findings": [],
      "files": {
        "reviewed": [],
        "skipped": [],
        "not_reviewed": [
          {
            "path": "api/router.go",
            "cause": "Timed out after 10m0s (review budget 10m0s) during step 9; the last tool call was read on api/router.go."
          }
        ]
      },
      "failures": [
        {
          "files": ["api/router.go"],
          "message": "Timed out after 10m0s (review budget 10m0s) during step 9; the last tool call was read on api/router.go.",
          "cause": {
            "kind": "timeout",
            "message": "Timed out after 10m0s (review budget 10m0s) during step 9; the last tool call was read on api/router.go."
          }
        }
      ],
      "notes": [],
      "batches": 1,
      "batches_finished": 0,
      "duration_seconds": 600.0,
      "tokens": { "input": 98120, "output": 2210, "reasoning": 0, "cache_read": 76400, "cache_write": 5200 }
    }
  ],
  "comment": {
    "markdown": "<!-- pergent -->\n### ❌ 1 blocking issue\n\n...\n\n<!-- pergent:findings ... -->",
    "findings_block": "<!-- pergent:findings ... -->"
  }
}
```

The `markdown` and `findings_block` values are shortened here. `comment.markdown` is the whole comment, ready to post. A caller that passes `--carried` gets a partial review, covering only the files not carried: it must merge that result with its previous review before posting `comment.markdown`.

## Error result

`status: "error"` means no review was produced. It has `error` and a ready-to-post comment, and no `skills`, timing or budget.

```json
{
  "schema_version": 1,
  "status": "error",
  "pergent_version": "0.1.0",
  "base": "4f1c2a9e8b7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b",
  "head": "9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d3e2f1a0b",
  "error": {
    "code": "commit_missing",
    "message": "commit 4f1c2a9e8b7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b is not in the checkout"
  },
  "comment": {
    "markdown": "<!-- pergent -->\n⚠️ **pergent couldn't review this MR:** commit 4f1c2a9e8b7d6c5b4a3f2e1d0c9b8a7f6e5d4c3b is not in the checkout"
  }
}
```

The comment is exactly a `<!-- pergent -->` line (the marker a completed comment starts with too, so the caller can update the one pergent comment), then `⚠️ **pergent couldn't review this MR:** ` followed by `error.message` with a backslash before every ASCII punctuation character. The message can name files from the checkout, and the escaping keeps it from rendering as a link, HTML or other markup; it renders as the message itself. pergent adds no trailing period. `error.message` is one line of plain text, unescaped, with credentials redacted. `base` and `head` are the raw flag values, omitted only when the flag was not given (or came after the flag that stopped parsing). On a `usage` error they may hold the malformed value that caused it.

## Fields

Top level:

| Field | Type | Meaning |
|---|---|---|
| `schema_version` | number | Always `1` in this version. |
| `status` | string | `completed` or `error`. |
| `pergent_version` | string | The pergent version that produced the result. |
| `base`, `head` | string | The raw `--base` and `--head` values: the commits that were reviewed. Omitted when the flag was not given; on a `usage` error they may be malformed. |
| `started_at`, `finished_at` | string | RFC 3339, UTC. Completed results only. |
| `budget_seconds` | number | The review's `--timeout` in seconds. Completed results only. |
| `skills` | array | One entry per skill, in the order loaded. Completed results only. A completed result with no skills has no `skills` key. |
| `error` | object | `code` (one of the [error codes](#error-codes)) and `message`. Error results only. |
| `provider_error` | object | The most severe classified provider error in any skill's `failures` (`auth`, then `billing`, `quota`, `rate_limit`; the first in skill and batch order on a tie). Completed results only; omitted when no failure has one. Same shape as `failures[].cause.provider_error`. New in v0.11.0. An additive field: `schema_version` stays `1`, and a reader that doesn't know it can ignore it. In a [multi review](concepts/multi-review.md) judge Job it also covers the judge runs' errors (and the errors of the verification run on the judge model, for a skill with 1 usable reviewer), with `role` set to `judge` and `provider` and `model` the judge's. A reviewer's own provider errors stay in the reviewer's result. |
| `multi_review` | object | Set only by a [multi review](concepts/multi-review.md) judge Job (`--multi-review`). `reviewers` is one `{number, usable}` per `--reviewer`, in flag order, `number` from 1. `usable` is `true` when the reviewer's file could be read and is a review of this `base` and `head`; a usable reviewer can still be unusable for one skill (see `skills[].multi_review.failed`). `judge` is `{provider, model, judged}`: `judged` is `false` with `--no-judge`, and then `provider` and `model` are omitted. |
| `rules` | object | `{built_in, entries, built_in_names}`: the path rule list this review used. `built_in` says whether the built-in rules were on, `entries` counts every entry (team entries and built-ins in use). The object is set on every completed result of a pergent that knows rules, even when no file had a rule, so a caller can tell "no rule matched" from "this pergent does not use rules". Absent from an error result. `built_in_names` is set only when `--built-in-rules` chose built-ins and at least one is known: the names in use, in `builtin.yaml` order, never a name pergent did not know. With `built_in` true and no `built_in_names`, all built-ins were on. Additive fields: `schema_version` stays `1`. See [Path rules](concepts/rules.md). |
| `comment` | object | The rendered comment. See below. |

`comment`:

| Field | Meaning |
|---|---|
| `markdown` | The full comment, rendered with `--max-comment-size`. Each finding's ID is shown in its row as `id <code>…</code>`. For an error result it is the error comment. |
| `findings_block` | The hidden `<!-- pergent:findings ... -->` block on its own. Completed results only. |

Each entry of `skills`:

| Field | Type | Meaning |
|---|---|---|
| `name` | string | The skill's name. |
| `verdict` | string | `no_blocking_issues`, `has_blocking_issues` or `failed` (any batch failed). |
| `confidence` | number | 1–5: the model's own judgement of how safe the change is to merge, from what it reviewed, before caps. The lowest score among the skill's finished batches. Omitted when no batch finished or when any finished batch gave no score. See below. |
| `confidence_reason` | string | The model's one-sentence reason for that lowest score. Omitted when empty or when `confidence` is omitted. |
| `findings` | array | The skill's findings, from the batches that finished. |
| `summaries` | array | `{batch, text}`: the model's summary of each batch. Omitted when empty. |
| `checks` | array | One entry per batch that reported a checklist: `batch`, `dropped` (valid checks beyond the per-answer limit), `findings` (the number of findings in that batch) and `checks`, a list of `{section, name, status, detail}` where `status` is `pass`, `fail` or `n/a`. Omitted when no batch reported checks. |
| `files.reviewed` | array | Paths the skill reviewed. The verdict covers these files and nothing else. |
| `files.deleted` | array | The reviewed files the change deleted: a subset of `files.reviewed`. Set only with `--check-deleted`, for a deleted file whose batch finished. A path the change also adds again (a type change, such as a file that becomes a symlink) is never listed. Omitted when empty. An additive field: `schema_version` stays `1`, and a reader that doesn't know it can ignore it. |
| `files.renamed` | array | `{path, from}`: the reviewed files the change renamed without changing them, with `path` the new path (also in `files.reviewed`) and `from` the old one. Set only with `--check-deleted`, for a rename a finished run checked for references. Omitted when empty. Also additive. |
| `files.rules` | array | `{path, rule}`: the path rule each reviewed file was checked with, in `files.reviewed` order, only for files that had one. `rule` is `repo:<glob>`, `dashboard:<set>:<glob>` or `built-in:<name>`. A skill with `rules: false` has none. Omitted when empty. Also additive. |
| `files.carried` | array | Paths the caller's previous review covers; not reviewed in this run. Omitted when empty. |
| `files.skipped` | array | `{path, rule}`: files left out, the machine-readable record of what was not reviewed. `rule` is one of the values in [What a verdict covers](#what-a-verdict-covers). |
| `files.not_reviewed` | array | `{path, cause}`: in-scope files whose batch failed. `cause` is plain one-line text. |
| `failures` | array | One entry per batch that did not finish: `files`, `message` (plain one-line text: the failure's own message, if any, followed by the cause's message) and, when known, `cause` with `kind` and `message`. `kind` is `context_overflow`, `timeout`, `opencode_error`, `step_limit`, `exit_error`, `no_answer` or `cancelled` (the review was stopped by `SIGTERM` or `SIGINT` while opencode ran). A cause of kind `opencode_error` may carry `provider_error`: `class` (`quota`, `billing`, `auth` or `rate_limit`), `status` (the HTTP status; omitted when opencode gave none), `provider` and `model` (`OPENCODE_PROVIDER` and `OPENCODE_MODEL`, omitted when unset: opencode 2's error names no provider). The first three mean waiting will not help, and pergent did not start the run again. The provider's own response body is never in the result. Omitted when the error has no class (a 5xx, a connection error, anything else). Also additive. |
| `notes` | array | Plain-text notes, such as "Checks omitted to fit the 10 MB result limit." When the run had `--dismissals` entries for the skill and the model left findings out because of them, one note lists them: `Left out because of past dismissals: <title> (<rejected title>); ...`, at most 20 entries followed by `and N more`. It is a note, not a field, and never changes the verdict. With `--compaction`, a note says how many times the context was full in all runs of the skill: `The context was full 2 times, so the model continued from a summary.` (`1 time` for one). When pergent could not read the session of a run, a note says `pergent could not check if the context was compacted.` A skill can have both. There is no note when no run was compacted and every session was read. A multi review keeps the notes of its reviewers and adds the note of the judge run. It lists the same text only once. These notes never change the verdict. |
| `batches`, `batches_finished` | number | Batches the skill needed, and how many finished. |
| `duration_seconds` | number | Wall-clock time for the skill, to a tenth of a second. |
| `tokens` | object | Token counts summed over every run of the skill: batch, repair, verification and cross-batch runs, retries included. `input` and `output` are what the provider reports as input and output. `reasoning`, `cache_read` and `cache_write` are counted apart: pergent does not add them to `input` or `output` (whether a provider's own output already contains reasoning is up to the provider); they are new in pergent v0.9.0, and an older pergent leaves them out. An additive field: `schema_version` stays `1`, and a reader that doesn't know them can ignore them. A provider that reports no usage gives zeros. |
| `runs` | array | One entry per opencode run of the skill, in the order of `run`. Omitted when the skill started no run. Raw counts only: pergent adds no prices. See below. |
| `multi_review` | object | Multi review judge Job only. `reviewers`: the numbers of the reviewers usable for this skill, ascending; never `null` (`[]` when none is). `failed`: the numbers of the others, ascending; omitted when empty. A failed reviewer's blocking findings are still merged when its skill failed only by a failure, a batch that did not finish or a file not reviewed. `judge`: `ok`, `failed`, `skipped` (`--no-judge`, more than 200 findings, the budget was short, or the run could not start) or `not_run` (nothing to judge). `judge_cause`: `{kind, message, provider_error}` of a failed judge run, when the run reported one. `exact_merge`: `true` when the findings were merged by file, line and title with no judge answer; omitted when `false`. The skill's `tokens` and `runs` are the judge's own. |

Each entry of `runs`:

| Field | Type | Meaning |
|---|---|---|
| `run` | string | pergent's label of the run. |
| `prompt_bytes` | number | The agent prompt pergent wrote. Without `OPENCODE_PROVIDER` the prompt is also the first attachment, `review-instructions.md`. |
| `attachments` | array | `{name, bytes}` for each attached file. |
| `tokens` | object | The same five counts as the skill's `tokens`. |
| `tool_totals` | object | `{calls, bytes}` for `read`, `grep`, `glob`, `list` and `other`. |
| `compaction` | object | Only with `--compaction` on; omitted when it is off or has no effect. `count` is how many times opencode replaced a full context with a summary, retries included. `unread` is `true` when pergent could not read the session of the run, so `count` can be too low. The tokens of the summaries are in the run's `tokens`, not in `steps`. An additive field: `schema_version` stays `1`. For example `{"count": 1, "unread": false}`. |
| `steps` | array | One entry per model step started, retries included. Each has `attempt`, `tokens` (zeros for a step that never finished) and `tools`. Each tool has `tool`, `target`, `bytes` (what the tool returned to the model) and `failed`. `target` is `repository`, `pergent` (pergent's own temp files, such as attachments, the on-demand diffs and their index), `tool_output` (a long result opencode saved) or `outside` (anything else). It is omitted for `other`. A target is never a path. `tools` keeps at most 500 calls per attempt, while `tool_totals` counts every call, so a cut shows when the two counts differ. |

For example:

```json
{
  "run": "1/1",
  "prompt_bytes": 5200,
  "attachments": [{"name": "diff.patch", "bytes": 40100}],
  "tokens": {"input": 9100, "output": 640, "reasoning": 0, "cache_read": 0, "cache_write": 0},
  "tool_totals": {
    "read": {"calls": 1, "bytes": 1200},
    "grep": {"calls": 0, "bytes": 0},
    "glob": {"calls": 0, "bytes": 0},
    "list": {"calls": 0, "bytes": 0},
    "other": {"calls": 0, "bytes": 0}
  },
  "steps": [
    {
      "attempt": 1,
      "tokens": {"input": 9100, "output": 640, "reasoning": 0, "cache_read": 0, "cache_write": 0},
      "tools": [{"tool": "read", "target": "repository", "bytes": 1200}]
    }
  ]
}
```

`confidence` is the model's own score. A caller showing it applies the caps first: a blocking finding caps it at 3, a failed skill is not scored, and a `deleted`, `binary`, `vendored`, `lockfile` or `generated` skip caps it at 4 (`render.SkillScore` does this). A skill with `verdict: failed` may still carry `confidence`; the caller applies the "not scored" cap. It is information only and says nothing about approval.

Each entry of `findings`:

| Field | Type | Meaning |
|---|---|---|
| `id` | string | Short ID, unique within this result. See below. |
| `fingerprint` | string | Stable identity of the finding across runs, 12 hex characters. Derived from the skill, the file and the normalised title, so it survives line moves. A finding the model reworded keeps the previous fingerprint only on the same file and line. |
| `file` | string | Path from the repo root. |
| `line` | number | Line in the head version. On a file in `files.deleted`, the line in the deleted file. Omitted when the finding has none. |
| `end_line` | number | Last line of the range that starts at `line`. Omitted when not given. |
| `severity` | string | `blocking` or `suggestion`. |
| `title` | string | One-line title. |
| `explanation` | string | Why it is a problem. |
| `suggested_fix` | string | A proposed fix. Omitted when empty. |
| `suggestion` | string | The exact replacement text for lines `line` to `end_line` (or `line` alone). Omitted when empty, and always omitted on a file in `files.deleted`. |
| `linked` | object | `{repo, file, line}`: the caller, in a linked repository, that an impact finding says the change breaks. `repo` is the link's name from `--linked-repos`. Set only on a finding of the `impact` skill and only when pergent found the file and line in the clone. Omitted on every other finding. An additive field: `schema_version` stays `1`, and a reader that doesn't know it can ignore it. |
| `multi_review` | object | Multi review judge Job only. `found_by`: the numbers of the reviewers with a finding in the group, ascending; never `null`. It can hold a reviewer in the skill's `multi_review.failed`: its skill failed, but its blocking findings from the batches that finished still count. `also`: the fingerprints of the group's other findings; a dismissal of any of them dismisses this one. A caller that applies dismissals through `also` must pass every dismissal it applies to the judge Job with `--mr-dismissals`, or a judge link could join a finding it dismisses to another reviewer's real one. `judge_disagreed` and `reason`: the judge said the finding is not real, so it became a suggestion; `reason` is the judge's reason on one line. `rated_suggestion_by`: the reviewers that had only a suggestion in the group while one reviewer said blocking. `unjudged`: the judge gave no usable answer about the finding, so it stays blocking. Each field but `found_by` is omitted when empty or `false`. |

`failures[].message` and `files.not_reviewed[].cause` are one line of plain text with no markdown and no opencode stderr, made for machines. The markdown version is in `comment.markdown`.

### What a verdict covers

A skill's `verdict` covers only its `files.reviewed`. A file in `files.skipped` was never shown to the model, and its `rule` says why:

| `rule` | Applies when |
|---|---|
| `deleted` | The change deletes the file. With `--check-deleted` it applies only to a deletion that cannot be batched (a binary or empty file, or a file the platform sent with no content) and to a deleted file the read rules deny (`*.env`, `*.env.*` but not `*.env.example`; in agent mode also `*.pem`, `*.key`, `*.tfvars`), whose removed lines never reach a run; any other deletion in the skill's scope is batched and is reviewed once its batch finishes (a vendored, lockfile or generated deletion keeps that rule, and one too big for a batch is in `not_reviewed`). A deletion outside the skill's scope (not matched by `paths`, or matched by `exclude`) stays `deleted`, as without the switch. |
| `binary` | git shows the file as binary (its own NUL-byte check, with `.gitattributes` read from the base commit). |
| `no content changes` | The diff has no content hunks, for example a rename or mode change only. With `--check-deleted`, a pure rename in the skill's scope that a finished run checked for references is reviewed instead (in `files.renamed`); one past the list's cap of 200 stays here. |
| `lockfile` | The file name is a known lockfile (`go.sum`, `package-lock.json`, `yarn.lock` and the like). A skill's `paths` can opt it back in. |
| `vendored` | A path segment is `vendor`, `node_modules` or `third_party`. A skill's `paths` can opt it back in. |
| `generated` | The base commit's `.gitattributes` marks it `linguist-generated`, or the change shows a generated-file header ("Code generated ... DO NOT EDIT" and the like) that the base version of the file already had. A skill's `paths` can opt it back in. |
| `out of scope` | The skill has `paths` and none matches. |
| `excluded by skill` | One of the skill's `exclude` patterns matches. |

Only `.gitattributes` and the generated header come from the base commit. `lockfile` and `vendored` are fixed path rules, and `binary`, `deleted` and `no content changes` follow the change itself, so a change decides on its own whether those apply to it. A change whose files are all skipped gets `files.reviewed: []` and `no_blocking_issues`.

Without `--check-deleted` (the default), every deleted file is in `files.skipped` with the rule `deleted`, and `files.deleted` and `files.renamed` are absent. With the switch on, a deleted file outside the skill's scope keeps the rule `deleted` too. With it, a deleted file in the skill's scope is batched and judged on its removed lines, so it is in `files.reviewed`, and in `files.deleted`, when its batch finished. `files.reviewed` holds a deleted file only when `files.deleted` lists it. A deleted file in a batch that failed is in `files.not_reviewed`, and the skill is `failed`. A pure rename counts as reviewed (in `files.reviewed` under its new path and in `files.renamed`) only when a finished run saw the reference list. The schema stays version 1: the two fields are new and omitted when empty, so an older reader ignores them and an older pergent never sets them. See [Deleted files](concepts/deleted-files.md) for what is checked.

A skill with deleted or renamed files in its scope and nothing to batch (for example a change that only deletes) gets one run with no diff, so its verdict follows that run's findings. If that run fails or never starts, the verdict is `failed`, with a `failures` entry that has an empty `files` list. A pure rename that run checked is in `files.reviewed`; when it only checked deletions that cannot be batched, `files.reviewed` stays empty. Renames past the cap leave the note `N renamed files were not checked for references` (`1 renamed file was not checked for references` for one).

A caller deciding on approval must therefore not treat `no_blocking_issues` as approval when `files.reviewed` is empty, when `files.carried` is non-empty (those files were not reviewed in this run, so the verdict says nothing about them), or when `files.skipped` holds `deleted`, `binary`, `vendored`, `lockfile` or `generated` entries, unless its own policy accepts those changes unreviewed.

### Finding IDs

An ID is the first 6 characters of the fingerprint. If two different fingerprints in the same result share those 6 characters, both are grown to 8 characters, then 9, 10 and so on until every ID is unique. Findings with the same fingerprint (the same finding in two places of one result) share one ID.

IDs are only unique within one result and can change between pushes. Store a dismissal by **fingerprint**, and resolve a short ID against the latest result to get it.

### Size limit

A result is at most 10 MB. If the encoded JSON is larger, pergent drops every skill's `runs` (usage data) first, then, if that is not enough, every skill's per-batch `checks`, and then every skill's `summaries`, adding a note to each skill that lost something. Verdicts, findings, failures, files and the rendered comment are always kept. If the result is still too large, pergent delivers an `internal` error result instead.

Credentials are redacted from every string of the result before it leaves pergent. That includes the value of `PERGENT_RESULT_TOKEN`, if it is at least 8 characters long.

## Error codes

| Code | Exit | Meaning |
|---|---|---|
| `usage` | 2 | A bad flag, a missing input, or two skills with the same name. Also a trusted input, a `--result` file, `$HOME` or `$XDG_CONFIG_HOME` that resolves inside `--repo-path`. |
| `checkout_missing` | 3 | `--repo-path` is not a git work tree, or is not the top of one. |
| `commit_missing` | 3 | `--base` or `--head` is not in the checkout. |
| `head_mismatch` | 3 | The checkout's `HEAD` is not `--head`. |
| `diff_failed` | 3 | `git diff` between the two commits failed. |
| `skills_invalid` | 3 | A skill file or `--skills-dir` could not be loaded, including a folder in `--skills-dir` without a `SKILL.md` and a `paths` or `exclude` pattern with bad glob syntax or that can never match a file. |
| `untrusted_instructions` | 3 | The checkout has instruction files below its root, a symlink to its root, a symlink to outside it, or a symlink whose real target a read rule denies (such as `prod.env`), and `--scrub-instructions` was not passed. |
| `internal` | 3 | Anything else: git older than 2.40, a failure while scrubbing, or a result over 10 MB that runs, checks and summaries could not shrink enough. |

The list is fixed in version 1.

## Exit codes

| Code | Meaning |
|---|---|
| `0` | A result was produced and every requested delivery succeeded. This includes a review where every skill failed: read the verdicts. |
| `2` | Usage error. pergent delivers an error result with code `usage` only when it could parse a delivery target (`--result`, or `--result-url` with `PERGENT_RESULT_TOKEN` set). |
| `3` | No review was possible. The error result was delivered. |
| `4` | At least one delivery failed. This is also the code for an error result (other than `usage`) that could not be delivered. |

`--result` and `--result-url` can be combined. Both are attempted, and a failure of either gives exit 4.

A crash, an out-of-memory kill, a deadline kill or an image pull failure delivers no result at all. The caller must treat "no result arrived" as an error too, for example by reading the Job's status.

## Delivery

| Target | Behaviour |
|---|---|
| `--result <path>` | Writes `<path>.tmp`, fsyncs it, then renames it to `<path>`, so a reader never sees a partial file. |
| `--result -` | Writes the JSON to stdout. stdout carries nothing else in agent mode; all logs go to stderr. |
| `--result-url <url>` | `POST` with `Content-Type: application/json` and `Authorization: Bearer $PERGENT_RESULT_TOKEN`. |

Each HTTP request times out after 30 seconds; a timeout is a connection error and is retried. HTTP replies:

| Reply | Meaning | pergent does |
|---|---|---|
| 2xx | Accepted | Done. |
| 409 | The receiver already has a result for this run | Not retried. **Counts as delivered.** |
| 401, 403 | Bad or expired token | Not retried. Delivery failed. |
| 413 | Body too large | Not retried. Delivery failed. |
| Other 4xx | Rejected | Not retried. Delivery failed. |
| 429, 5xx, connection error | Transient | Retried with waits of 2s, 4s, 8s, 16s, then 30s, until 5 minutes have passed since the first try. Then delivery failed. |
| Redirect (3xx) | | Never followed. The endpoint must answer the POST itself, so a redirecting endpoint fails. |

After a `SIGTERM` the whole HTTP delivery gets 20 seconds, with a single retry after 1s, so it fits Kubernetes' 30-second grace period. A delivery already under way when the signal arrives is stopped 20 seconds after it.

## Compatibility

Version 1 changes only by adding fields. A reader must ignore fields it does not know. Renaming a field, removing one, or changing the meaning of one requires `schema_version: 2`.

The skill's `runs` field, its `runs[].compaction`, and the multi review fields (`multi_review`, `skills[].multi_review`, `findings[].multi_review` and `provider_error.role`), are additive. A result that is not from a multi review judge Job has none of them. `schema_version` stays `1`.

The `panel` fields of v0.11.0 are removed; no caller ever received them.

`--previous` reads a result with this schema. A file with another `schema_version`, or one that cannot be read, is ignored with a warning and the review runs as a first review.
