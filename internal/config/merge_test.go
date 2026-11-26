package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadMerged(t *testing.T) {
	tests := []struct {
		name, base, project string
		wantErr             bool
		errContains         []string
		errOmits            []string
		wantMySQL           map[string]*MySQL
		check               func(*testing.T, *File)
	}{
		{name: "recursive overlay and explicit zero values", base: `{"models":{"main":{"provider":"openai","api_key":"test-key","model":"old","max_tokens":100},"other":{"model":"retained"}},"roles":{"primary":"main"},"critique":{"concurrency":7,"max_turns":20},"auto_stage":true,"language_prompt":"Chinese","ignore":["*.log"]}`, project: `{"models":{"main":{"model":"new","max_tokens":0}},"critique":{"concurrency":0},"auto_stage":false,"language_prompt":"","ignore":[]}`, check: func(t *testing.T, f *File) {
			m, err := f.Resolve()
			if err != nil {
				t.Fatal(err)
			}
			if m.Model != "new" || m.Provider != "openai" || m.APIKey != "test-key" || m.MaxTokens != 0 || f.Models["other"].Model != "retained" {
				t.Fatalf("bad model merge: %+v", f.Models)
			}
			if f.AutoStage || f.LanguagePromptOrDefault() != "" || len(f.Ignore) != 0 || f.Critique.Concurrency != 0 || f.Critique.MaxTurns != 20 {
				t.Fatalf("bad merge: %+v", f)
			}
		}},
		{name: "missing project inherits global", base: `{"ignore":["*.log"]}`, check: func(t *testing.T, f *File) {
			if !reflect.DeepEqual(f.Ignore, []string{"*.log"}) {
				t.Fatal(f.Ignore)
			}
		}},
		{name: "project only", project: `{"ignore":["logs/**"]}`, check: func(t *testing.T, f *File) {
			if !reflect.DeepEqual(f.Ignore, []string{"logs/**"}) {
				t.Fatal(f.Ignore)
			}
		}},
		{name: "arrays replace", base: `{"ignore":["*.log"]}`, project: `{"ignore":["*.tmp"]}`, check: func(t *testing.T, f *File) {
			if !reflect.DeepEqual(f.Ignore, []string{"*.tmp"}) {
				t.Fatal(f.Ignore)
			}
		}},
		{name: "grep exclusions inherit independently", base: `{"grep_ignore":["*.tbl"]}`, project: `{"ignore":["*.log"]}`, check: func(t *testing.T, f *File) {
			if !reflect.DeepEqual(f.GrepIgnore, []string{"*.tbl"}) || !reflect.DeepEqual(f.Ignore, []string{"*.log"}) {
				t.Fatalf("grep_ignore=%v, ignore=%v", f.GrepIgnore, f.Ignore)
			}
		}},
		{name: "project replaces grep exclusions", base: `{"grep_ignore":["*.bin"]}`, project: `{"grep_ignore":["*.tbl"]}`, check: func(t *testing.T, f *File) {
			if !reflect.DeepEqual(f.GrepIgnore, []string{"*.tbl"}) {
				t.Fatal(f.GrepIgnore)
			}
		}},
		{name: "empty array clears grep exclusions", base: `{"grep_ignore":["*.tbl"]}`, project: `{"grep_ignore":[]}`, check: func(t *testing.T, f *File) {
			if len(f.GrepIgnore) != 0 {
				t.Fatal(f.GrepIgnore)
			}
		}},
		{name: "null resets", base: `{"ignore":["*.log"],"grep_ignore":["*.tbl"],"auto_stage":true,"language_prompt":"English"}`, project: `{"ignore":null,"grep_ignore":null,"auto_stage":null,"language_prompt":null}`, check: func(t *testing.T, f *File) {
			if len(f.Ignore) != 0 || len(f.GrepIgnore) != 0 || f.AutoStage || f.LanguagePrompt != nil {
				t.Fatalf("%+v", f)
			}
		}},
		{name: "both missing", wantErr: true},
		{
			name:    "project overrides individual MySQL source fields",
			base:    `{"mysql":{"levels":{"dsn_env":"LEVEL_DSN","description":"old"},"items":{"dsn_env":"ITEM_DSN","description":"Items"}}}`,
			project: `{"mysql":{"levels":{"description":"Level EXP"},"items":{"dsn_env":"PROJECT_ITEM_DSN"}}}`,
			wantMySQL: map[string]*MySQL{
				"levels": {DSNEnv: "LEVEL_DSN", Description: "Level EXP"},
				"items":  {DSNEnv: "PROJECT_ITEM_DSN", Description: "Items"},
			},
		},
		{
			name:      "project disables a single MySQL source",
			base:      `{"mysql":{"levels":{"dsn_env":"LEVEL_DSN"},"items":{"dsn_env":"ITEM_DSN"}}}`,
			project:   `{"mysql":{"levels":null}}`,
			wantMySQL: map[string]*MySQL{"levels": nil, "items": {DSNEnv: "ITEM_DSN"}},
		},
		{name: "project clears MySQL config with null", base: `{"mysql":{"items":{"dsn_env":"ITEM_DSN"}}}`, project: `{"mysql":null}`},
		{name: "project completes MySQL source", base: `{"mysql":{"items":{"description":"Items"}}}`, project: `{"mysql":{"items":{"dsn_env":"ITEM_DSN"}}}`, wantMySQL: map[string]*MySQL{"items": {DSNEnv: "ITEM_DSN", Description: "Items"}}},
		{name: "project inline DSN completes global source", base: `{"mysql":{"items":{"dsn_env":"ITEM_DSN"}}}`, project: `{"mysql":{"items":{"dsn":"reader:pw@/items"}}}`, wantMySQL: map[string]*MySQL{"items": {DSN: "reader:pw@/items", DSNEnv: "ITEM_DSN"}}},
		{name: "DSN in dsn_env is rejected without echoing it", project: `{"mysql":{"items":{"dsn_env":"reader:secretpw@tcp(10.0.0.1:3306)/items"}}}`, wantErr: true, errContains: []string{"items", "dsn_env", "\"dsn\""}, errOmits: []string{"secretpw"}},
		{name: "enabled database needs DSN environment variable", project: `{"mysql":{"items":{"description":"Items"}}}`, wantErr: true, errContains: []string{"mysql", "items", "dsn", "dsn_env"}},
		{name: "enabled database needs a name", project: `{"mysql":{"   ":{"dsn_env":"ITEM_DSN"}}}`, wantErr: true, errContains: []string{"mysql", "name"}},
		{name: "invalid project JSON", base: `{}`, project: `{`, wantErr: true},
		{name: "invalid base not hidden by project", base: `{"auto_stage":"yes"}`, project: `{"auto_stage":false}`, wantErr: true},
		{name: "invalid array type", project: `{"ignore":"*.log"}`, wantErr: true},
		{name: "invalid pattern", project: `{"ignore":["../*.log"]}`, wantErr: true},
		{name: "invalid global grep pattern despite override", base: `{"grep_ignore":["../secret"]}`, project: `{"grep_ignore":[]}`, wantErr: true, errContains: []string{"global.json", "grep_ignore", "../secret"}},
		{name: "invalid project grep list", project: `{"grep_ignore":"*.tbl"}`, wantErr: true, errContains: []string{"config.json", "grep_ignore"}},
		{name: "null document", project: `null`, wantErr: true},
		{name: "array document", project: `[]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			base := filepath.Join(dir, "global.json")
			if tt.base != "" {
				if err := os.WriteFile(base, []byte(tt.base), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.project != "" {
				if err := os.MkdirAll(filepath.Join(dir, ".reviewer"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".reviewer", "config.json"), []byte(tt.project), 0600); err != nil {
					t.Fatal(err)
				}
			}
			f, err := LoadMerged(base, dir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error=%v", err)
			}
			for _, part := range tt.errOmits {
				if strings.Contains(err.Error(), part) {
					t.Errorf("error %q leaks %q", err, part)
				}
			}
			for _, part := range tt.errContains {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q missing %q", err, part)
				}
			}
			if err == nil && !reflect.DeepEqual(f.MySQL, tt.wantMySQL) {
				t.Errorf("mysql=%+v, want %+v", f.MySQL, tt.wantMySQL)
			}
			if err == nil && tt.check != nil {
				tt.check(t, f)
			}
		})
	}
}
