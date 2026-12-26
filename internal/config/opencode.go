package config

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gopaytech/pergent/internal/checkout"
)

// AgentName is the opencode agent that carries the skill prompt and step limit.
// It is set as default_agent and passed via --agent; opencode would otherwise
// run its built-in "build" agent and ignore our agent definition.
const AgentName = "pergent"

// TempPrefix starts the name of each of pergent's own temp directories (the
// batch attachments, the on-demand diffs). The external_directory rule allows
// reading them.
const TempPrefix = "pergent-"

// DataDirPrefix starts the name of each run's opencode data directory. It must
// not start with "pergent-": the external_directory rule for pergent's temp
// directories would then let a run read the auth.json and the session database
// inside it.
const DataDirPrefix = "opencode-data-pergent-"

// StateDirPrefix starts the name of each run's opencode state directory
// (XDG_STATE_HOME), which holds the shared server's service.json. The same
// rule as DataDirPrefix applies: it must not start with "pergent-".
const StateDirPrefix = "opencode-state-pergent-"

// PromptFileName is the file, next to opencode.json, that holds the agent's
// prompt. The config names it with a {file:} token.
const PromptFileName = "agent-prompt.md"

type openCodeConfig struct {
	Schema       string                      `json:"$schema,omitempty"`
	Model        string                      `json:"model"`
	DefaultAgent string                      `json:"default_agent"`
	Instructions []string                    `json:"instructions,omitempty"`
	Provider     map[string]openCodeProvider `json:"provider"`
	Agent        map[string]openCodeAgent    `json:"agent"`
	Permission   map[string]any              `json:"permission"`
	Compaction   openCodeCompaction          `json:"compaction"`
	LSP          bool                        `json:"lsp"`
	Snapshot     bool                        `json:"snapshot"`
	// Formatter is set (to false) by the scan only: a review cannot edit.
	Formatter *bool `json:"formatter,omitempty"`
}

type openCodeCompaction struct {
	Auto bool `json:"auto"`
	// Background is left out when nil, so the config with compaction off is
	// as it was before the setting.
	Background *bool `json:"background,omitempty"`
}

// compactionConfig is the config's compaction block. Off, a full context ends
// the run with a context overflow error, which pergent reports as the failure
// cause. On, opencode summarizes the conversation and goes on in the same run,
// with no background summaries: an unused one still costs tokens.
func compactionConfig(on bool) openCodeCompaction {
	if !on {
		return openCodeCompaction{}
	}
	return openCodeCompaction{Auto: true, Background: new(bool)}
}

type openCodeProvider struct {
	NPM     string                         `json:"npm,omitempty"`
	Options openCodeProviderOptions        `json:"options"`
	Models  map[string]openCodeModelLimits `json:"models,omitempty"`
}

type openCodeProviderOptions struct {
	APIKey  string `json:"apiKey"`
	BaseURL string `json:"baseURL,omitempty"`
}

type openCodeModelLimits struct {
	Limit *openCodeLimit `json:"limit,omitempty"`
}

type openCodeLimit struct {
	Context int `json:"context"`
	// Output is required by opencode's schema. A 0 here replaces opencode's
	// own value for the model: it then uses 32,000. Set both limits or
	// neither.
	Output int `json:"output"`
}

type openCodeAgent struct {
	// Description is left out when empty, so a built-in agent the config
	// changes (a scan's general and explore) keeps opencode's own text.
	Description string `json:"description,omitempty"`
	Mode        string `json:"mode"`
	Model       string `json:"model"`
	Steps       int    `json:"steps"`
	Prompt      string `json:"prompt,omitempty"`
	// Permission repeats the top-level block: opencode 2 appends an agent's
	// rules after every global one and the last match wins.
	Permission map[string]any `json:"permission,omitempty"`
}

// OpenCodeOptions configures GenerateOpenCodeConfigWith.
type OpenCodeOptions struct {
	// MaxTurns is the agent's step limit.
	MaxTurns int
	// ContextLimit overrides the model's context window when > 0; otherwise
	// opencode uses the limits from its model registry.
	ContextLimit int
	// OutputLimit is the most tokens one reply may use, thinking included,
	// when > 0; otherwise opencode uses its registry value or its own default.
	OutputLimit int
	// Compaction lets opencode summarize a full context and continue.
	Compaction bool
	// Prompt is the agent's system prompt.
	Prompt string
	// RepoPath is where AGENTS.md/CLAUDE.md are looked up when
	// ExplicitInstructions is false.
	RepoPath string
	// ExplicitInstructions makes Instructions the only instruction files:
	// nothing is auto-discovered in RepoPath. It is for runs where the repo
	// contents are not trusted.
	ExplicitInstructions bool
	// Instructions are absolute paths of instruction files, used only when
	// ExplicitInstructions is set.
	Instructions []string
	// DenySecretFiles additionally denies reading *.pem, *.key and *.tfvars.
	DenySecretFiles bool
	// Linked are the directories of linked repositories the run may read
	// through external_directory. Only an impact run sets it; every other run
	// reads nothing outside the repository and pergent's own temp files.
	Linked []string
	// Model is the run's model; nil is the one the environment names. The
	// key is always {env:OPENCODE_API_KEY}: the caller sets that variable in
	// the run's own environment (runner.Options.Env).
	Model *Model
}

// Model is the model a run uses, as OPENCODE_PROVIDER, OPENCODE_MODEL,
// OPENCODE_BASE_URL and OPENCODE_NPM name it.
type Model struct {
	Provider, Model, BaseURL, NPM string
}

// EnvModel is the model the environment names.
func EnvModel() Model {
	return Model{Provider: os.Getenv("OPENCODE_PROVIDER"), Model: os.Getenv("OPENCODE_MODEL"),
		BaseURL: os.Getenv("OPENCODE_BASE_URL"), NPM: os.Getenv("OPENCODE_NPM")}
}

// ReadRules returns the generated config's read permission, pattern to
// "allow" or "deny". Rules are last-match-wins, in the order encoding/json
// writes the keys (sorted): "*", "*.env", "*.env.*", "*.env.example", then
// with denySecretFiles "*.key", "*.pem", "*.tfvars". The patterns don't
// overlap with the earlier ones, so the order only matters relative to "*".
func ReadRules(denySecretFiles bool) map[string]string {
	rules := map[string]string{
		"*":             "allow",
		"*.env":         "deny",
		"*.env.*":       "deny",
		"*.env.example": "allow",
	}
	if denySecretFiles {
		rules["*.key"] = "deny"
		rules["*.pem"] = "deny"
		rules["*.tfvars"] = "deny"
	}
	return rules
}

// ReadDenied reports whether the read rules deny reading path (a path in the
// repository). Like opencode, "*" matches any run of characters, "/"
// included, and the last matching rule in key order wins. This is the only
// guard for the review's diff files: they are named by index, so opencode's
// own read rules never see the path a diff came from. If this ever matched
// differently from opencode, a denied file's diff could be readable.
func ReadDenied(path string, denySecretFiles bool) bool {
	rules := ReadRules(denySecretFiles)
	keys := make([]string, 0, len(rules))
	for k := range rules {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	denied := false
	for _, k := range keys {
		if wildcardMatch(k, path) {
			denied = rules[k] == "deny"
		}
	}
	return denied
}

// wildcardMatch reports whether s matches pattern, where "*" matches any run
// of characters (possibly empty) and every other character matches itself.
func wildcardMatch(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, last)
}

// linkedAllows are the external_directory patterns that let a run read the
// directory dir and everything below it. A directory that is not absolute, is
// the root, or has a wildcard character in its name gets none: the pattern
// would reach further than the one clone it is meant for.
func linkedAllows(dir string) []string {
	dir, ok := safeDir(dir)
	if !ok {
		return nil
	}
	return []string{dir, filepath.Join(dir, "*")}
}

// safeDir returns dir cleaned, and whether a permission pattern may name it:
// it must be absolute, not the root, and have no wildcard character in its
// name. A pattern on any other directory would reach further than the one
// directory it is meant for. The braces are refused too, so the path can
// carry no {env:} or {file:} token that opencode would expand.
func safeDir(dir string) (string, bool) {
	if dir == "" || !filepath.IsAbs(dir) || strings.ContainsAny(dir, "*?[]{}") {
		return "", false
	}
	dir = filepath.Clean(dir)
	if dir == string(filepath.Separator) {
		return "", false
	}
	return dir, true
}

// GeneratesConfig reports whether GenerateOpenCodeConfigWith writes a config
// in this environment. Without OPENCODE_PROVIDER it writes none, and opencode
// runs with its own config, none of the permissions below.
func GeneratesConfig() bool {
	return os.Getenv("OPENCODE_PROVIDER") != ""
}

// GenerateOpenCodeConfig writes a temporary opencode.json for one skill run.
// contextLimit overrides the model's context window when > 0; otherwise
// opencode uses the limits from its model registry.
func GenerateOpenCodeConfig(maxTurns int, contextLimit int, skillPrompt string, repoPath string) (string, func(), error) {
	return GenerateOpenCodeConfigWith(OpenCodeOptions{
		MaxTurns:     maxTurns,
		ContextLimit: contextLimit,
		Prompt:       skillPrompt,
		RepoPath:     repoPath,
	})
}

// GenerateOpenCodeConfigWith writes a temporary opencode.json as configured by o.
func GenerateOpenCodeConfigWith(o OpenCodeOptions) (string, func(), error) {
	maxTurns, contextLimit, skillPrompt := o.MaxTurns, o.ContextLimit, o.Prompt
	m := EnvModel()
	if o.Model != nil {
		m = *o.Model
	}

	// If no provider set, skip config generation — opencode uses its own config
	if !GeneratesConfig() {
		noop := func() {}
		return "", noop, nil
	}
	if m.Model == "" {
		return "", nil, fmt.Errorf("OPENCODE_MODEL is required when OPENCODE_PROVIDER is set")
	}

	fullModel, providers := providerConfig(m, contextLimit, o.OutputLimit)

	instructions := o.Instructions
	if !o.ExplicitInstructions {
		instructions = projectInstructions(o.RepoPath, o.DenySecretFiles)
	}

	// The block is also set on the agent: opencode 2 appends agent rules after
	// the global ones, so a user's global config cannot loosen it.
	permission := reviewPermission(o.DenySecretFiles, o.Linked)

	cfg := openCodeConfig{
		Schema:       "https://opencode.ai/config.json",
		Model:        fullModel,
		DefaultAgent: AgentName,
		Instructions: instructions,
		Provider:     providers,
		Agent: map[string]openCodeAgent{
			AgentName: {
				Description: "pergent review agent",
				Mode:        "primary",
				Model:       fullModel,
				Steps:       maxTurns,
				Permission:  permission,
			},
		},
		Permission: permission,
		Compaction: compactionConfig(o.Compaction),
		// opencode 2 never starts language servers. Before it, the read tool
		// started them whatever the permissions said, and a server can be a
		// program from the reviewed repo (opencode prefers its
		// node_modules/.bin/biome), running with the LLM key in its
		// environment. The setting is kept in case a version turns them on.
		LSP: false,
		// Snapshots run git in the checkout after each step and write to its
		// object store; a review writes nothing there.
		Snapshot: false,
	}

	return writeOpenCodeConfig(cfg, skillPrompt)
}

// providerConfig returns the model as opencode names it ("provider/model")
// and the provider block that declares it. contextLimit overrides the model's
// context window and outputLimit its max reply size, each when > 0. The limit
// block always has both numbers. opencode puts them over its own values, so
// a 0 replaces opencode's value: no output limit means a 32,000 fallback, and
// no context limit means replies are not fitted to the room left. Set both
// limits or neither.
func providerConfig(m Model, contextLimit, outputLimit int) (fullModel string, p map[string]openCodeProvider) {
	npm := m.NPM
	baseURL := m.BaseURL

	// Default to openai-compatible SDK when using a custom base URL
	// This forces /chat/completions instead of /responses
	if npm == "" && baseURL != "" {
		npm = "@ai-sdk/openai-compatible"
	}

	// The model is always declared: opencode doesn't know models served from a
	// custom base URL otherwise ("Model not found"). An entry without a limit
	// keeps the limits from opencode's model registry.
	modelEntry := openCodeModelLimits{}
	if contextLimit > 0 || outputLimit > 0 {
		modelEntry.Limit = &openCodeLimit{Context: contextLimit, Output: outputLimit}
	}

	return m.Provider + "/" + m.Model, map[string]openCodeProvider{
		m.Provider: {
			NPM: npm,
			Options: openCodeProviderOptions{
				APIKey:  "{env:OPENCODE_API_KEY}",
				BaseURL: baseURL,
			},
			Models: map[string]openCodeModelLimits{m.Model: modelEntry},
		},
	}
}

// reviewPermission is a review's permission block. It returns new maps on
// each call, so a caller may add to one without changing another.
func reviewPermission(denySecretFiles bool, linked []string) map[string]any {
	externalDirectory := map[string]string{
		"*": "deny",
		filepath.Join(os.TempDir(), TempPrefix+"*"):                                    "allow",
		filepath.Join(os.TempDir(), DataDirPrefix+"*", "opencode", "tool-output", "*"): "allow",
	}
	for _, dir := range linked {
		for _, pattern := range linkedAllows(dir) {
			externalDirectory[pattern] = "allow"
		}
	}

	// An allow-list: "*" denies every tool, then only the read tools are
	// allowed, so a tool opencode adds later (opencode 2 added execute,
	// question and image generation) is denied without a change here.
	// Rules are last-match-wins. encoding/json sorts map keys, and "*" sorts
	// before letters, so "*" is written first and the specific allows after it,
	// which is the order these rules need. The read patterns inside "read" are
	// emitted as "*", "*.env", "*.env.*", "*.env.example" (then "*.key",
	// "*.pem", "*.tfvars" with denySecretFiles) for the same reason.
	return map[string]any{
		"*":    "deny",
		"read": ReadRules(denySecretFiles),
		"glob": "allow",
		"grep": "allow",
		// "*": "deny" would also deny the files pergent attaches, the diffs and
		// the index it writes for runs (all in pergent-* temp directories), and
		// the <data>/opencode/tool-output folder where opencode saves a long tool
		// result and points the model at it, so those are allowed here. Only that
		// folder of the data directory is allowed. If a version moves it, that
		// read is denied. A denied call only fails that one tool call. An impact
		// run also reads its linked repositories' clones.
		"external_directory": externalDirectory,
		// Not a permission action in opencode 2; kept for compatibility.
		"doom_loop": "allow",
	}
}

// writeOpenCodeConfig writes cfg as opencode.json in a new temp directory,
// with prompt (when not empty) in a file next to it that AgentName's prompt
// names. cleanup removes the directory.
func writeOpenCodeConfig(cfg openCodeConfig, prompt string) (string, func(), error) {
	tmpDir, err := os.MkdirTemp("", "pergent-*")
	if err != nil {
		return "", nil, fmt.Errorf("creating temp dir: %w", err)
	}

	// opencode expands {env:VAR} and {file:path} over the whole config text, so
	// a prompt inside opencode.json would reach the model changed (a skill
	// body naming {env:GITLAB_TOKEN} would carry the token) or fail every run
	// (a stray {file:missing}). A {file:} token is replaced by the file's
	// content, which is not scanned again, so the prompt stays literal there.
	if prompt != "" {
		promptPath := filepath.Join(tmpDir, PromptFileName)
		// A "}" would end the token early.
		if strings.Contains(promptPath, "}") {
			os.RemoveAll(tmpDir)
			return "", nil, fmt.Errorf("temp dir path %q contains a closing brace, which opencode's {file:} cannot take", tmpDir)
		}
		if err := os.WriteFile(promptPath, []byte(prompt), 0600); err != nil {
			os.RemoveAll(tmpDir)
			return "", nil, fmt.Errorf("writing prompt: %w", err)
		}
		agent := cfg.Agent[AgentName]
		agent.Prompt = "{file:" + promptPath + "}"
		cfg.Agent[AgentName] = agent
	}

	configPath := filepath.Join(tmpDir, "opencode.json")
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		os.RemoveAll(tmpDir)
		return "", nil, fmt.Errorf("marshaling config: %w", err)
	}

	if err := os.WriteFile(configPath, data, 0644); err != nil {
		os.RemoveAll(tmpDir)
		return "", nil, fmt.Errorf("writing config: %w", err)
	}

	cleanup := func() {
		os.RemoveAll(tmpDir)
	}

	return configPath, cleanup, nil
}

// projectInstructions returns the repo's AGENTS.md (or else CLAUDE.md) as an
// absolute path. The subprocess runs with OPENCODE_DISABLE_PROJECT_CONFIG, which
// also stops opencode from finding these files itself, so they are passed
// explicitly. Like opencode, only the first match is used.
//
// A file may be a symlink, but only to a regular file inside the repo that
// the read rules (with denySecretFiles) allow. Any other link would put a
// file the agent must not read, or one outside the repo such as
// /proc/self/environ, in the model's context. Such a link is skipped with a
// warning and the next name is tried. The repo root itself may be reached
// through a symlink, so real paths are compared.
func projectInstructions(repoPath string, denySecretFiles bool) []string {
	if repoPath == "" {
		repoPath = "."
	}
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		return nil
	}
	root, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		path := filepath.Join(abs, name)
		linfo, err := os.Lstat(path)
		if err != nil {
			continue
		}
		isLink := linfo.Mode()&os.ModeSymlink != 0
		skip := func(why string) {
			if isLink {
				log.Printf("warning: not using %s as instructions: %s", path, why)
			}
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			skip("the link does not resolve")
			continue
		}
		if info, err := os.Stat(real); err != nil || !info.Mode().IsRegular() {
			skip("it is not a link to a regular file")
			continue
		}
		if !checkout.Within(root, real) {
			skip("the link leaves the repository")
			continue
		}
		rel, err := filepath.Rel(root, real)
		if err != nil || ReadDenied(filepath.ToSlash(rel), denySecretFiles) {
			skip("the read rules deny its target")
			continue
		}
		return []string{path}
	}
	return nil
}
