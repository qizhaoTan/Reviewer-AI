package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qizhaoTan/Reviewer-AI/internal/config"
	"github.com/qizhaoTan/Reviewer-AI/internal/tool"
)

func TestOptionalMySQLTools(t *testing.T) {
	const env = "REVIEWER_TEST_OPTIONAL_MYSQL_DSN"
	configured := map[string]*config.MySQL{"game": {DSNEnv: env, Description: "game levels"}}
	for _, tt := range []struct {
		name    string
		sources map[string]*config.MySQL
		dsn     string
		wantErr string
	}{
		{"unconfigured", nil, "", ""},
		{"source disabled", map[string]*config.MySQL{"game": nil}, "", ""},
		{"missing DSN", configured, "", env},
		{"invalid DSN", configured, "private-invalid-value", "valid MySQL DSN"},
		{"missing database", configured, "reader:password@/", "database name"},
		{"configured", configured, "reader:password@/game", ""},
		{"inline DSN", map[string]*config.MySQL{"game": {DSN: "reader:password@/game"}}, "", ""},
		{"inline DSN wins over environment", map[string]*config.MySQL{"game": {DSN: "reader:password@/game", DSNEnv: env}}, "private-invalid-value", ""},
		{"invalid inline DSN", map[string]*config.MySQL{"game": {DSN: "private-invalid-value"}}, "", "valid MySQL DSN"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(env, tt.dsn)
			readTools, key, err := readOnlyTools(&config.File{MySQL: tt.sources})
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || (tt.dsn != "" && strings.Contains(err.Error(), tt.dsn)) {
					t.Fatal("expected an actionable configuration error without its DSN")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			query, lookupErr := tool.FindToolByName(readTools, "mysql_query")
			enabled := tt.sources["game"] != nil
			if (lookupErr == nil) != enabled || (key != "") != enabled {
				t.Fatalf("configured=%v, lookup=%v, key present=%v", enabled, lookupErr, key != "")
			}
			if enabled {
				result := query.Execute(t.Context(), "", json.RawMessage(`{"source":"unknown","operation":"list_tables"}`))
				if !result.IsError || !strings.Contains(result.Output, "unknown source") {
					t.Fatal("unknown source must be rejected before connecting")
				}
			}
		})
	}
}

func TestReadOnlyToolsIgnore(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	const table = "conf/tbl/base_account_level.tbl"
	const logFile = "debug.log"
	const source = "level.go"
	const configFile = ".reviewer/config.json"
	for path, content := range map[string]string{
		table:      "[" + strings.Repeat(`{"level":375},`, 1000) + `{"level":376}]`,
		logFile:    `{"level":375}`,
		source:     "package level\n// Example payload: " + `{"level":375}`,
		configFile: `{"models":{"test":{"provider":"openai","model":"test","api_key":"test","base_url":"https://example.invalid/v1"}},"roles":{"primary":"test"},"ignore":["*.log"],"grep_ignore":["*.tbl"]}`,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	interactive, err := buildInteractive(filepath.Join(root, "no-global-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, backend := range []string{"ripgrep", "stdlib"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "stdlib" {
				t.Setenv("PATH", t.TempDir())
			} else if _, err := exec.LookPath("rg"); err != nil {
				t.Skip("rg unavailable")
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
					for _, tt := range []struct {
						name    string
						tool    string
						args    string
						want    string
						reject  []string
						wantErr bool
					}{
						{"grep content", "grep", `{"pattern":"\"level\":3[5-9][0-9]","output_mode":"content"}`, source + ":2:", []string{table, logFile}, false},
						{"grep files", "grep", `{"pattern":"level","no_ignore":true}`, source, []string{table, logFile}, false},
						{"grep forced table", "grep", `{"pattern":"level","glob":"*.tbl","no_ignore":true}`, "没有内容匹配", nil, false},
						{"grep forced log", "grep", `{"pattern":"level","glob":"*.log","no_ignore":true}`, "没有内容匹配", nil, false},
						{"glob visibility", "glob", `{"pattern":"**/*","no_ignore":true}`, table, []string{logFile}, false},
						{"read table", "read_file", `{"path":"conf/tbl/base_account_level.tbl"}`, `{"level":375}`, nil, false},
						{"read log", "read_file", `{"path":"debug.log"}`, "ignore", nil, true},
					} {
						t.Run(tt.name, func(t *testing.T) {
							selected, err := tool.FindToolByName(stage.tools, tt.tool)
							if err != nil {
								t.Fatal(err)
							}
							result := selected.Execute(t.Context(), root, json.RawMessage(tt.args))
							if result.IsError != tt.wantErr || !strings.Contains(result.Output, tt.want) {
								t.Fatalf("IsError=%v, expected %v and output containing %q, got %.200s", result.IsError, tt.wantErr, tt.want, result.Output)
							}
							for _, path := range tt.reject {
								if strings.Contains(result.Output, path) {
									t.Fatalf("%s returned excluded file %s", tt.tool, path)
								}
							}
						})
					}
				})
			}
		})
	}
}
