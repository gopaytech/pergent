package scan

import (
	"fmt"
	"strings"
)

// Category is one scan category: a key the user types and the text that names
// its blocks in the skill.
type Category struct {
	Key, Text string
}

// Categories are the 18 scan categories. The keys are a contract with
// pergent.sh: the same 18, in the same order. The texts follow the block
// references of the skill (FILE.md#Class name).
var Categories = []Category{
	{"injection", "ATTACK-CLASSES.md#Injection"},
	{"access-control", "ATTACK-CLASSES.md#Access control"},
	{"resource-file", "ATTACK-CLASSES.md#Resource and file handling"},
	{"crypto-secrets", "ATTACK-CLASSES.md#Cryptography and secrets"},
	{"business-logic", "ATTACK-CLASSES.md#Business logic"},
	{"feature-abuse", "ATTACK-CLASSES.md#Feature abuse and data leakage"},
	{"chained", "ATTACK-CLASSES.md#Chained vulnerabilities and trust boundaries"},
	{"obvious", "ATTACK-CLASSES.md#Obvious things"},
	{"web-auth", "every WEB-PROTOCOL-AND-AUTH.md block"},
	{"client-side", "every CLIENT-SIDE.md block"},
	{"cloud-deployment", "every CLOUD-AND-DEPLOYMENT.md block"},
	{"supply-chain", "every SUPPLY-CHAIN-AND-RELEASE.md block"},
	{"ai-llm", "every AI-AND-LLM.md block"},
	{"data-isolation", "every DATA-ISOLATION-AND-LIFECYCLE.md block"},
	{"protocols-rpc", "every PROTOCOLS-RPC-AND-MESSAGING.md block"},
	{"resource-exhaustion", "every RESOURCE-EXHAUSTION-AND-AVAILABILITY.md block"},
	{"memory-safety", "every MEMORY-SAFETY-AND-BINARY.md block"},
	{"desktop-mobile", "every DESKTOP-MOBILE-AND-LOCAL-IPC.md block"},
}

// ParseCategories reads a comma list of category keys. It returns nil for a
// full scan (blank input), else the keys in Categories order.
func ParseCategories(v string) ([]string, error) {
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	known := map[string]bool{}
	for _, c := range Categories {
		known[c.Key] = true
	}
	seen := map[string]bool{}
	for _, item := range strings.Split(v, ",") {
		k := strings.TrimSpace(item)
		switch {
		case k == "":
			return nil, fmt.Errorf("an empty scan category in %q", v)
		case !known[k]:
			return nil, fmt.Errorf("unknown scan category %q", k)
		case seen[k]:
			return nil, fmt.Errorf("scan category %q is listed twice", k)
		}
		seen[k] = true
	}
	var keys []string
	for _, c := range Categories {
		if seen[c.Key] {
			keys = append(keys, c.Key)
		}
	}
	return keys, nil
}

// ScopeLine is the prompt sentence for a scoped run. It is empty for no keys.
func ScopeLine(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	text := map[string]string{}
	for _, c := range Categories {
		text[c.Key] = c.Text
	}
	var parts []string
	for _, k := range keys {
		parts = append(parts, text[k])
	}
	return "Scoped run of these attack-class blocks only: " + strings.Join(parts, "; ") +
		". Seed ledger units only for them and record every other unit as out_of_scope, never as covered. Say in the report that coverage is partial; run_status follows the usual rules."
}
