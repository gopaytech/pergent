# Scan categories and Continue, pergent CLI half: Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `pergent scan` can run a scoped scan of some of the 18 categories (`--categories` / `PERGENT_SCAN_CATEGORIES`), can build on an earlier scan through a new `continue` key in the prior file (with `changed-files.txt` and a skip line in the task prompt, or a fallback to Fresh when the skill changed), and reports `categories` and `continue_ignored` in the envelope.

**Architecture:** `internal/scan` gets one new file, `categories.go`, with the 18 keys in contract order, the key to prompt text map, `ParseCategories` and `ScopeLine`. `prior.go` decodes the optional `continue` key, checks the changed paths, and `WritePrior` now returns a `PriorRun` (run folder, `changed-files.txt` path, `continue_ignored`). `TaskLine` appends the scope line and the skip line after the manifest's task text, so the manifest and the Fresh prompt do not change. `cmd/scan.go` parses the new input, passes it through, and fills the 2 new envelope fields on every envelope it sends.

**Tech Stack:** Go 1.24, `encoding/json` (strict decode), `flag`. No new dependency.

**Spec:** pergent.sh repo, docs/superpowers/specs/2026-11-30-scan-scope-continue-design.md. Its section "Appendix: the contract between the 2 repositories" pins every shared name and shape; this plan copies them verbatim. pergent.sh is built apart from this plan.

## Findings (checked on `origin/master` 2b6f0c7)

| # | Fact | Where |
|---|---|---|
| 1 | The prompt is the manifest's `task` text, filled by `Manifest.TaskLine(TaskValues)`. It starts `Full audit mode.` (the skill's workflow mode, not the scope). The manifest caps `task` at 2000 bytes; text added after `TaskLine` is not part of that cap. | `security-skills/security-audit/pergent-scan.yaml:8-11`, `internal/scan/manifest.go:68-71`, `:114-128` |
| 2 | Tests find the output and prior folders in the message with `Output directory: (.+?)\. Prior run:` and `Prior run: (.+?)\. Do not`. Text appended at the end keeps both working. | `cmd/scan_test.go:96`, `:575` |
| 3 | `ReadPrior` decodes with `DisallowUnknownFields`, which also applies to nested structs. Duplicate keys are refused first by `jsonschema.Decode`. `MaxPrior` is 800 KiB. | `internal/scan/prior.go:18`, `:61-89` |
| 4 | `WritePrior` returns `(string, error)`: the folder `<dir>/run-1`, or `""` when it wrote nothing. 7 test calls use it. | `internal/scan/prior.go:110-133`, `internal/scan/prior_test.go:38-180` |
| 5 | `cmd` calls `writePrior` after `loadScanSkill`, so the manifest's pinned `commit` is known there. The prior folder is `<work>/prior`, inside `$TMPDIR/pergent-scan-*`, which the agents may read. | `cmd/scan.go:358-398`, `:664-683` |
| 6 | Every envelope goes through `scan.Build`: early ends through `scanner.end` (usage, setup, source, signal) and the normal end at `cmd/scan.go:437`. `TestEnvelopeJSONNames` expects exactly 9 top-level keys. | `cmd/scan.go:306-315`, `internal/scan/envelope.go:66-77`, `internal/scan/envelope_test.go:253` |
| 7 | The ledger checker requires on a `covered` unit: an owner `agent_id`, non-empty `reviewed_paths` and `local_checks`, empty `result_fingerprints` and `unresolved`. Each check needs `agent_id`, `reviewed_paths` (non-empty), `invariant`, `method`, `result`, `artifact`. `method: "source"` needs `artifact: null`; `method: "local"` needs an artifact under `agents/<check.agent_id>/artifacts/` that the new run does not have. The unit's `reviewed_paths` must be exactly the union of its checks' `reviewed_paths`. An attempt's owner may not be the unit's owner or a live check's owner. | the pinned skill's `validate-coverage-ledger.cjs`, `validateChecks`, `validateReviewedPathOwnership`, `validateStateInvariants`, `validateAttempts` |
| 8 | A block reference in the skill's ledger is `FILE.md#` plus the class name as written in bold. The 8 core class names in `ATTACK-CLASSES.md` match the spec's table. | the pinned skill's `RECONNAISSANCE.md` ("canonical_refs"), `ATTACK-CLASSES.md` |
| 9 | The `pergent scan` inputs are listed only in `docs/concepts/security-scan.md` ("Inputs"). `docs/reference/configuration.md` lists the review flags only. So the scan's CLI reference is that Inputs table. | |

## Global Constraints

- The 18 keys, in this order everywhere (parse output, envelope, docs): `injection, access-control, resource-file, crypto-secrets, business-logic, feature-abuse, chained, obvious, web-auth, client-side, cloud-deployment, supply-chain, ai-llm, data-isolation, protocols-rpc, resource-exhaustion, memory-safety, desktop-mobile`. `other` is not a key.
- Input: flag `--categories`, default the value of `PERGENT_SCAN_CATEGORIES` (the `--prior` pattern, so a set flag wins). A comma list; each item is trimmed. An empty or unset value (after trim) is a full scan. An unknown key (`other` and any case change such as `Obvious` included), a duplicate key or an empty item is a usage error: exit 2 and the `failed` envelope `the scan could not start: the inputs are not valid`.
- Prior file: `{"state": {...}, "dismissed": [...], "continue": {"skill_commit": "<40 hex>", "changed_files": [...] | null}}`. `continue` is optional; JSON `null` is the same as no key. Inside it, any other key is a decode error (the whole prior is dropped with a warning, as today). `changed_files`: JSON `null` or a missing key = unknown, `[]` = nothing changed.
- A changed path is valid when it is not empty, does not start with `/`, has no `..` path part (split on `/`), and has no `\`, NUL, CR or LF. One invalid path makes the whole list unknown, with a log line; it is never an error.
- `continue_ignored` is exactly `the skill changed` or `""`. It is set when `continue` is present and its `skill_commit` is not byte-equal to the manifest's `commit` (an empty or missing `skill_commit` counts as not equal).
- Envelope: 2 new top-level keys, `categories` (a JSON array in key order, `[]` for a full scan, never `null`, on every envelope pergent sends) and `continue_ignored` (always present).
- `changed-files.txt` is written at `<prior dir>/changed-files.txt`, beside `run-1`: each path followed by `\n`, in the given order, mode 0600.
- Fresh stays byte for byte today's: with no categories and no `continue` key, the task line and the prior folder are unchanged.
- No release: no version bump, no tag, no version number in any file. The owner releases v0.15.0 apart from this plan. `MaxPrior` stays 800 KiB.
- Tests: run only exact test names, as `go test ./internal/scan -count=1 -run '^(TestA|TestB)$'`. Never `go test ./...`, never a package without `-run`, never `make test`. The full suite runs only on CI. Fast unit tests; tests in `cmd` that set env stay serial.
- Public repository: no company, product, customer or internal names, no person's name, no local paths and no email addresses in code, tests, docs or commit messages. Before each commit run the private-name scan and the email and local-path grep from the agent memory over the changed files; both print nothing.
- Commits: the owner's personal identity as the agent memory says, a conventional subject, and the co-author line the session gives. Test and commit as separate commands.
- Easy English in comments, help texts, log lines and docs.

## Review Focus

1. **A changed path with a newline.** Git allows `\n` in a file name. Written as is, it would split into 2 lines of `changed-files.txt`, and the model would read 2 wrong paths and skip a unit whose file changed. Expected: the list becomes unknown, nothing is skipped. Pinned in Task 2 (`TestReadPriorContinue`, rows `newline` and `carriage return`).
2. **The skill changed and there are dismissals.** Dropping the ledger must not drop the dismissed findings or `findings.json`, or old findings get new fingerprints. Expected: `findings.json` with the rejected records, no ledger, no `changed-files.txt`. Pinned in Task 2 (`TestWritePriorContinue`, row `skill changed with a dismissal`).
3. **A `continue` with no usable `skill_commit`** (`{}` or `""`). Expected: treated as a changed skill (ledger dropped, `continue_ignored` set), never as a match that lets units be skipped. Pinned in Task 2 (`TestWritePriorContinue`, row `empty skill commit`).
4. **Keys in a different order, with spaces or in another case.** `" obvious , injection "` must give `[injection obvious]` in key order, so pergent.sh's set compare and the envelope agree; `Obvious` is a usage error, not a silent full scan. Pinned in Task 1 (`TestParseCategories`) and Task 5 (`TestScanUsageErrors` row `category in upper case`).
5. **`categories` on an early end.** A usage error, a setup failure or a refused source still sends `"categories": [...]`, never `null` or a missing key, or pergent.sh reads a v0.15.0 envelope as an old image. Pinned in Task 4 (`TestBuildCategories`) and Task 5 (`TestScanCategories`, row `setup failure`).

---

### Task 1: The 18 category keys and the scope line

**Files:**
- Create: `internal/scan/categories.go`
- Test: `internal/scan/categories_test.go`

**Interfaces:**
- Produces:
  - `type Category struct{ Key, Text string }` and `var Categories = []Category{...}` (the 18, in key order).
  - `func ParseCategories(v string) ([]string, error)`: `nil, nil` for a full scan; else the keys in `Categories` order, whatever the input order.
  - `func ScopeLine(keys []string) string`: `""` for no keys.

| Key | Text |
|---|---|
| `injection` | `ATTACK-CLASSES.md#Injection` |
| `access-control` | `ATTACK-CLASSES.md#Access control` |
| `resource-file` | `ATTACK-CLASSES.md#Resource and file handling` |
| `crypto-secrets` | `ATTACK-CLASSES.md#Cryptography and secrets` |
| `business-logic` | `ATTACK-CLASSES.md#Business logic` |
| `feature-abuse` | `ATTACK-CLASSES.md#Feature abuse and data leakage` |
| `chained` | `ATTACK-CLASSES.md#Chained vulnerabilities and trust boundaries` |
| `obvious` | `ATTACK-CLASSES.md#Obvious things` |
| `web-auth` | `every WEB-PROTOCOL-AND-AUTH.md block` |
| `client-side` | `every CLIENT-SIDE.md block` |
| `cloud-deployment` | `every CLOUD-AND-DEPLOYMENT.md block` |
| `supply-chain` | `every SUPPLY-CHAIN-AND-RELEASE.md block` |
| `ai-llm` | `every AI-AND-LLM.md block` |
| `data-isolation` | `every DATA-ISOLATION-AND-LIFECYCLE.md block` |
| `protocols-rpc` | `every PROTOCOLS-RPC-AND-MESSAGING.md block` |
| `resource-exhaustion` | `every RESOURCE-EXHAUSTION-AND-AVAILABILITY.md block` |
| `memory-safety` | `every MEMORY-SAFETY-AND-BINARY.md block` |
| `desktop-mobile` | `every DESKTOP-MOBILE-AND-LOCAL-IPC.md block` |

- [ ] **Step 1: Write the failing tests**

`TestCategoryKeys`: the keys of `Categories`, joined with `,`, equal the Global Constraints list exactly; every `Text` is non-empty; no key is `other`.

`TestParseCategories`, a table on `ParseCategories`:

| name | input | want keys | want error containing |
|---|---|---|---|
| `unset` | `""` | `nil` | |
| `spaces only` | `"  "` | `nil` | |
| `one` | `"obvious"` | `[obvious]` | |
| `key order and spaces` | `" obvious , injection "` | `[injection obvious]` | |
| `all 18 reversed` | the 18 keys in reverse order | the 18 in key order | |
| `unknown` | `"sql"` | | `unknown scan category "sql"` |
| `other` | `"injection,other"` | | `unknown scan category "other"` |
| `upper case` | `"Obvious"` | | `unknown scan category "Obvious"` |
| `duplicate` | `"obvious,injection,obvious"` | | `scan category "obvious" is listed twice` |
| `empty item` | `"obvious,,injection"` | | `an empty scan category in "obvious,,injection"` |
| `trailing comma` | `"obvious,"` | | `an empty scan category in "obvious,"` |

`TestScopeLine`: `ScopeLine(nil) == ""`, and `ScopeLine([]string{"injection", "web-auth"})` is exactly:

```text
Scoped run of these attack-class blocks only: ATTACK-CLASSES.md#Injection; every WEB-PROTOCOL-AND-AUTH.md block. Seed ledger units only for them and record every other unit as out_of_scope, never as covered. Say in the report that coverage is partial; run_status follows the usual rules.
```

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./internal/scan -count=1 -run '^(TestCategoryKeys|TestParseCategories|TestScopeLine)$'`
Expected: build failure, `undefined: Categories`.

- [ ] **Step 3: Implement `categories.go`**

A comment above `Categories` says the keys are a contract with pergent.sh (the same 18, the same order) and that the texts follow the skill's block references (`FILE.md#Class name`). `ScopeLine` joins the texts of the keys with `; ` into the fixed sentence above.

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test ./internal/scan -count=1 -run '^(TestCategoryKeys|TestParseCategories|TestScopeLine)$'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/scan/categories.go internal/scan/categories_test.go
git commit -m "feat(scan): the 18 scan categories and the scoped run line"
```

### Task 2: The prior file's `continue` key

**Files:**
- Modify: `internal/scan/prior.go:16-23` (constants), `:48-52` (`Prior`), `:61-89` (`ReadPrior`), `:105-133` (`WritePrior`)
- Test: `internal/scan/prior_test.go` (`TestReadPriorRefuses`, the 7 `WritePrior` calls, new `TestReadPriorContinue`, `TestWritePriorContinue`, `TestSkipLine`)

**Interfaces:**
- Produces:
  - `const ChangedFilesName = "changed-files.txt"`, `const ContinueSkillChanged = "the skill changed"`.
  - `type Continue struct { SkillCommit string \`json:"skill_commit"\`; ChangedFiles *[]string \`json:"changed_files"\` }` (a nil pointer = unknown; a pointer to an empty slice = nothing changed).
  - `Prior.Continue *Continue \`json:"continue"\``.
  - `type PriorRun struct { Run, ChangedFiles, ContinueIgnored string }`: the run folder or `""`; the path of `changed-files.txt` or `""` (no skip line); `""` or `ContinueSkillChanged`.
  - `func WritePrior(p Prior, m Manifest, skillDir, dir string) (PriorRun, error)` (was `(string, error)`).
  - `func SkipLine(changedFiles string) string`.

- [ ] **Step 1: Write the failing tests**

Change the 7 existing `WritePrior` calls to read `.Run`; their assertions stay.

`TestReadPriorRefuses`, "file level" map, add:
- `"unknown continue key": {"state":{},"continue":{"skill_commit":"x","extra":1}}`
- `"continue not an object": {"state":{},"continue":[]}`
- `"skill commit not text": {"state":{},"continue":{"skill_commit":1}}`

`TestReadPriorContinue` (`pinned := "c1c8a8c1471069fb0e188eeaff69b8e8db6564a8"`), a table on `ReadPrior` of `{"state":{},"continue":{"skill_commit":"<pinned>","changed_files":<value>}}` unless the row says otherwise. Every row: no error.

| name | `changed_files` | want |
|---|---|---|
| `list` | `["src/a.go","b.go"]` | `*ChangedFiles == [src/a.go b.go]` |
| `empty list` | `[]` | `ChangedFiles != nil`, length 0 |
| `null` | `null` | `ChangedFiles == nil` |
| `missing key` | (key left out) | `ChangedFiles == nil` |
| `absolute` | `["/etc/x"]` | `ChangedFiles == nil`, `SkillCommit == pinned` |
| `dot dot part` | `["a/../b"]` | nil |
| `dot dot in a name is fine` | `["docs/v1..v2.md"]` | `[docs/v1..v2.md]` |
| `backslash` | `["a\\b"]` | nil |
| `nul` | `["a\u0000b"]` | nil |
| `newline` | `["a\nb"]` | nil |
| `carriage return` | `["a\rb"]` | nil |
| `empty path` | `["ok.go",""]` | nil |
| `continue null` | file `{"state":{},"continue":null}` | `p.Continue == nil` |
| `no continue` | file `{"state":{}}` | `p.Continue == nil` |

`TestWritePriorContinue`, a table on `WritePrior(p, m, skill, out)` with `m := priorManifest(); m.Commit = pinned`, `skill := copyFixtures(t, "report-schema.json")`, and `State: {"findings.json": "[]", "coverage-ledger.json": "[]"}` unless the row says otherwise:

| name | `Continue` | ledger in `run-1` | `ChangedFiles` and file content | `ContinueIgnored` |
|---|---|---|---|---|
| `no continue` | nil | yes | `""`, no file | `""` |
| `same skill, list` | `{pinned, &[src/a.go b.go]}` | yes | `<out>/changed-files.txt`, `"src/a.go\nb.go\n"` | `""` |
| `same skill, empty list` | `{pinned, &[]}` | yes | `<out>/changed-files.txt`, `""` | `""` |
| `same skill, unknown` | `{pinned, nil}` | yes | `""`, no file | `""` |
| `same skill, no ledger in state` | `{pinned, &[a.go]}`, state `findings.json` only | no | `""`, no file | `""` |
| `skill changed` | `{"0000000000000000000000000000000000000000", &[a.go]}` | no, `findings.json` yes | `""`, no file | `the skill changed` |
| `empty skill commit` | `{"", &[a.go]}` | no | `""`, no file | `the skill changed` |
| `skill changed with a dismissal` | as `skill changed`, plus one valid dismissal (the fixture from `TestWritePriorDismissalAdds`) | no | `""`, no file | `the skill changed`, and `findings.json` holds the `rejected` record |

Each row also checks `Run == <out>/run-1`, the file mode 0600 when the file exists, and that `p.State` still holds `coverage-ledger.json` after the call (the input is not changed).

`TestSkipLine`: `SkipLine("/w/prior/changed-files.txt")` is exactly:

```text
Changed files: /w/prior/changed-files.txt lists every repository path that changed since the prior run, one per line. A prior covered unit in this run's scope none of whose prior reviewed_paths is in changed-files.txt stays covered with `prior_covered_same_source`: copy its owner and evidence, and do not hunt it again. Copy only its local_checks with method source, each unchanged, set its reviewed_paths to the union of their reviewed_paths, and keep its attempts, result_fingerprints and unresolved empty. A prior covered unit with no source check is current work.
```

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./internal/scan -count=1 -run '^(TestReadPriorRefuses|TestReadPriorContinue|TestWritePriorContinue|TestSkipLine|TestWritePriorStateFiles|TestWritePriorNone)$'`
Expected: build failure, `p.Continue undefined` and `dir.Run undefined`.

- [ ] **Step 3: Implement**

- `ReadPrior`: after the dismissals, when `p.Continue != nil && p.Continue.ChangedFiles != nil`, check every path with an unexported `validChangedPath(string) bool` (the rule in Global Constraints). On the first bad one, set `ChangedFiles = nil` and `log.Printf("warning: prior: changed file %d is not a valid path; every prior unit counts as changed", i+1)`. The log names the index, never the path.
- `WritePrior`: copy the state files as today into a new map. When `p.Continue != nil` and `SkillCommit != m.Commit`, leave `ledgerFile` out and set `ContinueIgnored`. Then dismissals and the run folder as today. After the files are written, when `Continue` matched, `ChangedFiles != nil` and the written files hold `ledgerFile`, write `filepath.Join(dir, ChangedFilesName)` and set `PriorRun.ChangedFiles` to it. Update the doc comments of `Prior` (no longer only "the last complete scan") and `WritePrior`.
- `SkipLine`: `fmt.Sprintf` of the fixed text above with the path. The comment says why only source checks are copied (fact 7).

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test ./internal/scan -count=1 -run '^(TestReadPriorRefuses|TestReadPriorContinue|TestReadPriorSecretLayout|TestWritePriorContinue|TestSkipLine|TestWritePriorStateFiles|TestWritePriorNone|TestWritePriorDismissalReplaces|TestWritePriorDismissalAdds|TestWritePriorDropsBadDismissals)$'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/scan/prior.go internal/scan/prior_test.go
git commit -m "feat(scan): read the prior file's continue key and write changed-files.txt"
```

### Task 3: The task line carries the scope and skip lines

**Files:**
- Modify: `internal/scan/manifest.go:68-71` (`TaskValues`), `:114-128` (`TaskLine`)
- Test: `internal/scan/manifest_test.go:221` (`TestTaskLine`)

**Interfaces:**
- Consumes: `ScopeLine` (Task 1), `SkipLine` (Task 2).
- Produces: `TaskValues.Categories []string`, `TaskValues.ChangedFiles string`. `TaskLine` returns the filled task text, then `" " + ScopeLine(v.Categories)` when there are categories, then `" " + SkipLine(v.ChangedFiles)` when the path is set.

- [ ] **Step 1: Write the failing test**

Add to `TestTaskLine`, with `base := "Skill /s. Target /t. Commit abc. Output /o. Prior /p."`:
- No categories, no path: exactly `base` (the existing check, kept).
- `Categories: []string{"obvious"}`: exactly `base + " " + ScopeLine([]string{"obvious"})`.
- `ChangedFiles: "/w/prior/changed-files.txt"`: exactly `base + " " + SkipLine("/w/prior/changed-files.txt")`.
- Both: `base + " " + ScopeLine(...) + " " + SkipLine(...)`, scope line first.
- `ChangedFiles: "/w/{output}/changed-files.txt"`: the result contains `/w/{output}/changed-files.txt` (no placeholder is filled in the added lines).

- [ ] **Step 2: Run it to see it fail**

Run: `go test ./internal/scan -count=1 -run '^TestTaskLine$'`
Expected: build failure, `unknown field Categories in struct literal`.

- [ ] **Step 3: Implement `TaskLine` as in Interfaces**

- [ ] **Step 4: Run it to see it pass**

Run: `go test ./internal/scan -count=1 -run '^(TestTaskLine|TestParseManifestRepoFile)$'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/scan/manifest.go internal/scan/manifest_test.go
git commit -m "feat(scan): add the scope and skip lines to the task line"
```

### Task 4: The envelope reports `categories` and `continue_ignored`

**Files:**
- Modify: `internal/scan/envelope.go:66-77` (`Envelope`), `:93-106` (`EndInput`), `:163-183` (`build`)
- Test: `internal/scan/envelope_test.go:240` (`TestEnvelopeJSONNames`), new `TestBuildCategories`

**Interfaces:**
- Produces: `Envelope.Categories []string \`json:"categories"\``, `Envelope.ContinueIgnored string \`json:"continue_ignored"\``; `EndInput.Categories []string`, `EndInput.ContinueIgnored string`. `build` copies both through `redact.String` (the envelope rule), and makes a nil list `[]string{}`.

- [ ] **Step 1: Write the failing tests**

`TestEnvelopeJSONNames`: add `categories` and `continue_ignored` to the key list, expect 11 keys, and `string(m["categories"]) == "[]"` and `string(m["continue_ignored"]) == "\"\""`.

`TestBuildCategories`, a table on `Build`, reading the raw JSON of the 2 keys:

| name | `EndInput` | want `categories` | want `continue_ignored` |
|---|---|---|---|
| `full` | `Out: validOut()` | `[]` | `""` |
| `scoped` | `Out: validOut(), Categories: []string{"injection", "obvious"}` | `["injection","obvious"]` | `""` |
| `skill changed` | `Out: validOut(), ContinueIgnored: ContinueSkillChanged` | `[]` | `"the skill changed"` |
| `setup failure keeps them` | `Stop: StopSetup, SetupCause: "x", Categories: []string{"obvious"}` | `["obvious"]` | `""` |
| `last guard keeps them` | the input of `TestBuildLimits/last guard` (through `build` with `limits{envelope: 2500, sarif: 5000, results: 10}`), plus `Categories: []string{"obvious"}`; it still ends `failed` with `reasonCut` | `["obvious"]` | `""` |

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./internal/scan -count=1 -run '^(TestEnvelopeJSONNames|TestBuildCategories)$'`
Expected: build failure, `unknown field Categories in struct literal`.

- [ ] **Step 3: Implement as in Interfaces**

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test ./internal/scan -count=1 -run '^(TestEnvelopeJSONNames|TestBuildCategories|TestBuildStatusTable|TestBuildLimits|TestBuildRedacts)$'`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/scan/envelope.go internal/scan/envelope_test.go
git commit -m "feat(scan): report the categories and continue_ignored in the envelope"
```

### Task 5: `pergent scan` reads the categories and uses the Continue prior

**Files:**
- Modify: `cmd/scan.go:93-106` (`scanInputs`), `:116-194` (`parseScan`), `:198-214` (`scanner`), `:306-315` (`end`), `:398` and `:418-446` (`scan`), `:664-683` (`writePrior`)
- Test: `cmd/scan_test.go:63` (`scanEnv`), `:833` (`TestScanUsageErrors`), new `TestScanCategories`, `TestScanContinue`

**Interfaces:**
- Consumes: `scan.ParseCategories`, `scan.ScopeLine` (Task 1); `scan.PriorRun`, `scan.SkipLine`, `scan.ContinueSkillChanged`, `scan.ChangedFilesName` (Task 2); `TaskValues.Categories`, `.ChangedFiles` (Task 3); `EndInput.Categories`, `.ContinueIgnored` (Task 4).
- Produces: `scanInputs.categories []string`; `scanner.continueIgnored string`; `func (s *scanner) writePrior(m scan.Manifest, dir string) scan.PriorRun`.

- [ ] **Step 1: Write the failing tests**

`scanEnv`: add `"PERGENT_SCAN_CATEGORIES": ""` to the defaults.

`TestScanUsageErrors`, new rows (the table already wants exit 2, no run, and the inputs reason):
- `{"unknown category", []string{"--repo-path", repo, "--categories", "sql"}, nil}`
- `{"category other", []string{"--repo-path", repo, "--categories", "other"}, nil}`
- `{"duplicate category", []string{"--repo-path", repo, "--categories", "obvious,obvious"}, nil}`
- `{"category in upper case", []string{"--repo-path", repo}, map[string]string{"PERGENT_SCAN_CATEGORIES": "Obvious"}}`

Also in that test, the envelope's raw `categories` is `[]` for every row.

`TestScanCategories` (serial; one `scanClone`, one `scanSkillDir`): each row runs `runScan` with `--repo-path`, `--skill`, `--result` plus its args, and `fakeScan{files: allFixtures}`. Read the envelope file raw.

| name | args | env | want in `o.Message` | want `categories` |
|---|---|---|---|---|
| `full` | none | none | no `Scoped run` | `[]` |
| `flag` | `--categories obvious,injection` | none | `scan.ScopeLine([]string{"injection", "obvious"})` | `["injection","obvious"]` |
| `env` | none | `PERGENT_SCAN_CATEGORIES=web-auth` | `scan.ScopeLine([]string{"web-auth"})` | `["web-auth"]` |
| `empty flag beats env` | `--categories=` | `PERGENT_SCAN_CATEGORIES=obvious` | no `Scoped run` | `[]` |
| `setup failure` | `--categories obvious` and `--skill` set to an empty `t.TempDir()` (no manifest: `the skill is not usable`) | none | (no run) | `["obvious"]`, exit 3 |

`TestScanContinue` (serial; one clone, one skill; `pinned` is `scan.LoadManifest(skill).Commit`). Each row writes a prior file outside the clone: `{"state":{"findings.json":"[]","coverage-ledger.json":"[]"},"dismissed":[]` plus the row's `continue` value. Its `fakeScan.check` reads the prior run from `Prior run: (.+?)\. Do not`, sets `cf := filepath.Join(filepath.Dir(priorRun), scan.ChangedFilesName)`, and checks the run folder and the message while they still exist. Expect exit 0.

| name | `continue` | ledger in run | `cf` content | `SkipLine(cf)` in message | `continue_ignored` |
|---|---|---|---|---|---|
| `fresh` | (no key) | yes | no file | no | `""` |
| `same skill, list` | `{"skill_commit": pinned, "changed_files": ["src/a.go","b.go"]}` | yes | `"src/a.go\nb.go\n"` | yes | `""` |
| `same skill, nothing changed` | `{... "changed_files": []}` | yes | `""` | yes | `""` |
| `same skill, unknown` | `{... "changed_files": null}` | yes | no file | no | `""` |
| `same skill, bad path` | `{... "changed_files": ["../x"]}` | yes | no file | no | `""` |
| `skill changed` | `{"skill_commit": "0000000000000000000000000000000000000000", "changed_files": ["a.go"]}` | no (`findings.json` yes) | no file | no | `"the skill changed"` |

- [ ] **Step 2: Run the tests to see them fail**

Run: `go test ./cmd -count=1 -run '^(TestScanUsageErrors|TestScanCategories|TestScanContinue)$'`
Expected: FAIL: `flag provided but not defined: -categories` (exit 2 where 0 is wanted), and no `categories` or `continue_ignored` key in the envelope.

- [ ] **Step 3: Implement**

- `parseScan`: `flags.StringVar(&cats, "categories", getenv("PERGENT_SCAN_CATEGORIES"), "Scan only these categories, a comma list such as injection,obvious; empty scans all ($PERGENT_SCAN_CATEGORIES)")` after `--prior`. After the `PERGENT_TOKEN_BUDGET` check: `in.categories, err = scan.ParseCategories(cats)`; an error is `usage("%v", err)`.
- `end`: set `in.Categories, in.ContinueIgnored` from the scanner, beside `Commit` and `Manifest`.
- `writePrior` returns `scan.PriorRun` (`scan.PriorRun{}` on every failure, as today's `""`), sets `s.continueIgnored`, and logs `scan: continue ignored: the skill changed` when it is set, and `scan: continue: unchanged covered units may be skipped (%d changed files)` when `ChangedFiles` is set.
- `scan`: log `scan: scoped run of %d categories: %s` when there are categories. With `pr := s.writePrior(...)`, pass `Prior: pr.Run, Categories: in.categories, ChangedFiles: pr.ChangedFiles` to `TaskValues`, and `Categories` and `ContinueIgnored` to the final `scan.EndInput`.

- [ ] **Step 4: Run the tests to see them pass**

Run: `go test ./cmd -count=1 -run '^(TestScanUsageErrors|TestScanCategories|TestScanContinue|TestScanPrior|TestScanComplete|TestScanConfigWiring)$'`
Expected: PASS.
Run: `go vet ./internal/scan ./cmd` and `gofmt -l internal/scan cmd`
Expected: no output.

- [ ] **Step 5: Commit**

```bash
git add cmd/scan.go cmd/scan_test.go
git commit -m "feat(scan): scan categories and Continue in pergent scan"
```

### Task 6: Docs

**Files:**
- Modify: `docs/concepts/security-scan.md` (steps list `:10`, Inputs table `:26-44`, a new section "Categories" and a new section "The prior file" after "How the source arrives", the envelope example and field table `:90-118`)
- Modify: `CLAUDE.md:9-10` (the `cmd/scan.go` and `internal/scan/` lines)

- [ ] **Step 1: Write the docs**

- Step 4 of "What a scan does": the prior run is the state of the scan it builds on (the last complete scan for Fresh, the chosen scan for Continue) and the dismissed findings.
- Inputs table (the scan's CLI reference, fact 9): a row `--categories` / `$PERGENT_SCAN_CATEGORIES`: a comma list of category keys; empty or unset is a full scan; an unknown key, `other`, a key in another case, a duplicate or an empty item is a usage error; a set flag wins. The `--prior` row links to "The prior file".
- "Categories": a table of the 18 keys in order with what the scoped run audits (the Task 1 texts), and 3 lines: a scoped run seeds units only for these and records every other unit `out_of_scope`; `coverage.planned` then counts the in-scope units only; the keys are a contract with pergent.sh.
- "The prior file": the JSON shape from Global Constraints, and a table with one row per case (no `continue`; same skill with a list; same skill with `null`; skill changed) giving what pergent writes, the skip line, and `continue_ignored`. Then: where `changed-files.txt` is and its format; the path rule; that a carried covered unit keeps only its source-method checks, because a `local` check needs an artifact the new run owns; that a scan of an image older than v0.15.0 refuses the `continue` key, so pergent.sh leaves it out of a Fresh prior.
- Envelope: add `"categories": []` and `"continue_ignored": ""` to the example, and 2 rows to the field table (`categories`: the keys used, in key order, `[]` for a full scan, on every envelope; `continue_ignored`: `the skill changed` or `""`).
- `CLAUDE.md`: `cmd/scan.go` reads `--categories` (usage exit 2) and passes the `PriorRun` on; `internal/scan/` adds `categories.go` (`Categories`, `ParseCategories`, `ScopeLine`), the prior's `continue` key (`changed-files.txt`, `SkipLine`, the skill-commit compare), and the 2 envelope fields.

- [ ] **Step 2: Check**

Run: `go test ./internal/scan -count=1 -run '^TestManifestCommitMatchesDockerfile$'`
Expected: PASS (nothing in the image changed).
Run the private-name scan and the email and local-path grep from the agent memory over `git diff --name-only origin/master`.
Expected: no output.

- [ ] **Step 3: Commit**

```bash
git add docs/concepts/security-scan.md CLAUDE.md
git commit -m "docs: scan categories, the Continue prior and the new envelope fields"
```
