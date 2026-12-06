package skill

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/gopaytech/pergent/scope"
	"gopkg.in/yaml.v3"
)

//go:embed presets/*.md
var presetFiles embed.FS

var presets = map[string]string{
	"code-review":             "presets/code-review.md",
	"reliability-code-review": "presets/reliability-code-review.md",
}

type Skill struct {
	Name        string
	Body        string
	Paths       []string
	Exclude     []string
	CrossBatch  bool
	HasBlocking bool
	// NoRules turns path rules off for every run of the skill (frontmatter
	// rules: false). The zero value keeps them on, the default.
	NoRules bool
}

type frontmatter struct {
	Name       string   `yaml:"name"`
	Paths      []string `yaml:"paths"`
	Exclude    []string `yaml:"exclude"`
	CrossBatch bool     `yaml:"cross_batch"`
	// Rules is read as a node so only a YAML bool is taken: a typed bool
	// would also take "yes".
	Rules yaml.Node `yaml:"rules"`
}

var blockingHeading = regexp.MustCompile(`(?im)^#{1,6}\s*blocking\b`)

func Resolve(value string) (Skill, error) {
	if isFilePath(value) {
		return Load(value)
	}
	return LoadPreset(value)
}

// IsFilePath reports whether a --skill value names a file rather than a
// preset.
func IsFilePath(value string) bool { return isFilePath(value) }

func isFilePath(value string) bool {
	return strings.Contains(value, "/") || strings.HasSuffix(value, ".md")
}

func LoadPreset(name string) (Skill, error) {
	filename, ok := presets[name]
	if !ok {
		return Skill{}, fmt.Errorf("unknown preset skill: %q", name)
	}

	data, err := presetFiles.ReadFile(filename)
	if err != nil {
		return Skill{}, fmt.Errorf("reading preset skill: %w", err)
	}

	return parse(data, name)
}

func Load(path string) (Skill, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Skill{}, fmt.Errorf("reading skill file: %w", err)
	}

	base := filepath.Base(path)
	fallbackName := strings.TrimSuffix(base, filepath.Ext(base))
	return parse(data, fallbackName)
}

// LoadDir loads skills from a directory. Two layouts are accepted: top-level
// "*.md" files and "<name>/SKILL.md" folders. A folder, or a symlink to one
// (a Kubernetes ConfigMap volume makes every entry a symlink into ..data/),
// without a regular SKILL.md is an error; other files are ignored. The result
// is sorted by path. Entries starting with "." are skipped. A
// "<name>/SKILL.md" without a frontmatter name takes the folder name; a flat
// "*.md" file (including a top-level SKILL.md) takes its file name.
func LoadDir(dir string) ([]Skill, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading skills directory: %w", err)
	}

	type candidate struct {
		path     string
		fallback string
	}

	var candidates []candidate
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}

		isDir := entry.IsDir()
		if entry.Type()&os.ModeSymlink != 0 {
			if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
				isDir = info.IsDir()
			}
		}
		if isDir {
			path := filepath.Join(dir, name, "SKILL.md")
			if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("%s: a skill folder needs a SKILL.md file", filepath.Join(dir, name))
			}
			candidates = append(candidates, candidate{path: path, fallback: name})
			continue
		}

		if filepath.Ext(name) == ".md" {
			candidates = append(candidates, candidate{
				path:     filepath.Join(dir, name),
				fallback: strings.TrimSuffix(name, ".md"),
			})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].path < candidates[j].path })

	skills := make([]Skill, 0, len(candidates))
	for _, c := range candidates {
		path := c.path
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading skill file: %w", err)
		}

		s, err := parse(data, c.fallback)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		skills = append(skills, s)
	}

	return skills, nil
}

// CheckUnique returns an error naming the first skill name used twice.
func CheckUnique(skills []Skill) error {
	seen := make(map[string]bool, len(skills))
	for _, s := range skills {
		if seen[s.Name] {
			return fmt.Errorf("duplicate skill name %q", s.Name)
		}
		seen[s.Name] = true
	}
	return nil
}

// checkPatterns refuses a bad scope pattern: a skill that silently matches
// nothing would report a clean review on every change.
func checkPatterns(field string, patterns []string) error {
	for _, p := range patterns {
		if err := scope.CheckPattern(p); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}

func parse(data []byte, fallbackName string) (Skill, error) {
	content := string(data)
	var fm frontmatter
	body := content

	if bytes.HasPrefix(data, []byte("---\n")) {
		parts := strings.SplitN(content, "---\n", 3)
		if len(parts) >= 3 {
			if err := yaml.Unmarshal([]byte(parts[1]), &fm); err != nil {
				return Skill{}, fmt.Errorf("parsing frontmatter: %w", err)
			}
			body = strings.TrimSpace(parts[2])
		}
	}

	noRules := false
	if fm.Rules.Kind != 0 {
		if fm.Rules.Kind != yaml.ScalarNode || fm.Rules.Tag != "!!bool" {
			return Skill{}, errors.New("rules must be true or false")
		}
		noRules = strings.EqualFold(fm.Rules.Value, "false")
	}

	if err := checkPatterns("paths", fm.Paths); err != nil {
		return Skill{}, err
	}
	if err := checkPatterns("exclude", fm.Exclude); err != nil {
		return Skill{}, err
	}

	name := fm.Name
	if name == "" {
		name = fallbackName
	}

	return Skill{
		Name:        name,
		Body:        body,
		Paths:       fm.Paths,
		Exclude:     fm.Exclude,
		CrossBatch:  fm.CrossBatch,
		HasBlocking: blockingHeading.MatchString(body),
		NoRules:     noRules,
	}, nil
}
