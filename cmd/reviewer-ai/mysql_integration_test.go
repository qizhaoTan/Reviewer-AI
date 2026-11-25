package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/qizhaoTan/Reviewer-AI/internal/tool"
)

// Both DSNs must point to test databases with base_account_level(level, exp).
// Give level 350 exp=9100 in A and exp=42 in B. The test only reads these fixtures.
func TestMySQLIntegration(t *testing.T) {
	if os.Getenv("REVIEWER_TEST_MYSQL_A") == "" || os.Getenv("REVIEWER_TEST_MYSQL_B") == "" {
		t.Skip("set REVIEWER_TEST_MYSQL_A and REVIEWER_TEST_MYSQL_B to run the two-source MySQL integration test")
	}
	root := t.TempDir()
	t.Chdir(root)
	configPath := filepath.Join(root, "config.json")
	const configJSON = `{
		"models":{"test":{"provider":"openai","api_key":"test","model":"test","base_url":"https://example.invalid/v1"}},
		"roles":{"primary":"test"},
		"mysql":{
			"game":{"dsn_env":"REVIEWER_TEST_MYSQL_A","description":"Character progression"},
			"event":{"dsn_env":"REVIEWER_TEST_MYSQL_B","description":"Seasonal event rewards"}
		}
	}`
	if err := os.WriteFile(configPath, []byte(configJSON), 0600); err != nil {
		t.Fatal(err)
	}
	interactive, err := buildInteractive(configPath)
	if err != nil {
		t.Fatal(err)
	}

	for _, stage := range []struct {
		name  string
		tools []tool.ITool
	}{
		{"review", interactive.Deps.Tools},
		{"critique", interactive.Deps.CritiqueTools},
		{"reply", interactive.ReplyTools},
	} {
		t.Run(stage.name, func(t *testing.T) {
			query, err := tool.FindToolByName(stage.tools, "mysql_query")
			if err != nil {
				t.Fatal(err)
			}
			wireSchema, err := json.Marshal(query.Definition().InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			var schema struct {
				Properties struct {
					Source struct {
						Enum        []string
						Description string
					}
				}
			}
			if err := json.Unmarshal(wireSchema, &schema); err != nil {
				t.Fatal(err)
			}
			source := schema.Properties.Source
			if !slices.Equal(source.Enum, []string{"event", "game"}) ||
				!strings.Contains(source.Description, `"game":"Character progression"`) ||
				!strings.Contains(source.Description, `"event":"Seasonal event rewards"`) {
				t.Fatalf("model-visible source options = %+v", source)
			}

			for _, tt := range []struct {
				name string
				args string
				rows []string
			}{
				{"list tables", `{"source":"game","operation":"list_tables","table":"base_account_level"}`, []string{`["base_account_level"]`}},
				{"describe table", `{"source":"game","operation":"describe_table","table":"base_account_level","columns":["level","exp"]}`, []string{`["level",`, `["exp",`}},
				{"select game", `{"source":"game","operation":"select","table":"base_account_level","columns":["level","exp"],"filters":[{"column":"level","op":"eq","value":350}],"limit":1}`, []string{`["350","9100"]`}},
				{"select event", `{"source":"event","operation":"select","table":"base_account_level","columns":["level","exp"],"filters":[{"column":"level","op":"eq","value":350}],"limit":1}`, []string{`["350","42"]`}},
			} {
				t.Run(tt.name, func(t *testing.T) {
					got := query.Execute(t.Context(), root, json.RawMessage(tt.args))
					if got.IsError {
						t.Fatal(got.Output)
					}
					for _, row := range tt.rows {
						if !strings.Contains(got.Output, "\n"+row) {
							t.Errorf("missing row %s in %s", row, got.Output)
						}
					}
				})
			}
		})
	}
}
