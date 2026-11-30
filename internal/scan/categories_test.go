package scan

import (
	"reflect"
	"strings"
	"testing"
)

const wantKeys = "injection,access-control,resource-file,crypto-secrets,business-logic,feature-abuse,chained,obvious,web-auth,client-side,cloud-deployment,supply-chain,ai-llm,data-isolation,protocols-rpc,resource-exhaustion,memory-safety,desktop-mobile"

func allKeys() []string { return strings.Split(wantKeys, ",") }

func TestCategoryKeys(t *testing.T) {
	var keys []string
	for _, c := range Categories {
		keys = append(keys, c.Key)
		if c.Text == "" {
			t.Errorf("category %q has no text", c.Key)
		}
		if c.Key == "other" {
			t.Errorf("other must not be a key")
		}
	}
	if got := strings.Join(keys, ","); got != wantKeys {
		t.Errorf("keys = %s, want %s", got, wantKeys)
	}
}

func TestParseCategories(t *testing.T) {
	rev := allKeys()
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr string
	}{
		{"unset", "", nil, ""},
		{"spaces only", "  ", nil, ""},
		{"one", "obvious", []string{"obvious"}, ""},
		{"key order and spaces", " obvious , injection ", []string{"injection", "obvious"}, ""},
		{"all 18 reversed", strings.Join(rev, ","), allKeys(), ""},
		{"unknown", "sql", nil, `unknown scan category "sql"`},
		{"other", "injection,other", nil, `unknown scan category "other"`},
		{"upper case", "Obvious", nil, `unknown scan category "Obvious"`},
		{"duplicate", "obvious,injection,obvious", nil, `scan category "obvious" is listed twice`},
		{"empty item", "obvious,,injection", nil, `an empty scan category in "obvious,,injection"`},
		{"trailing comma", "obvious,", nil, `an empty scan category in "obvious,"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseCategories(tt.in)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestScopeLine(t *testing.T) {
	if got := ScopeLine(nil); got != "" {
		t.Errorf("ScopeLine(nil) = %q", got)
	}
	want := "Scoped run of these attack-class blocks only: ATTACK-CLASSES.md#Injection; every WEB-PROTOCOL-AND-AUTH.md block. Seed ledger units only for them and record every other unit as out_of_scope, never as covered. Say in the report that coverage is partial; run_status follows the usual rules."
	if got := ScopeLine([]string{"injection", "web-auth"}); got != want {
		t.Errorf("got %q", got)
	}
}
