package prompt

import (
	"testing"

	"github.com/qizhaoTan/Reviewer-AI/internal/schema"
)

func TestIgnorePolicy(t *testing.T) {
	tests := []struct {
		name         string
		old, current []string
		want         bool
	}{
		{"legacy", nil, nil, true}, {"same", []string{"*.log"}, []string{"*.log"}, true},
		{"added", nil, []string{"*.log"}, false}, {"removed", []string{"*.log"}, nil, false},
		{"changed", []string{"*.log"}, []string{"*.tmp"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MatchesIgnorePolicy(BuildInitial(nil, "Respond in Chinese.\nUse concise language.", tt.old, nil), tt.current, nil); got != tt.want {
				t.Fatalf("got %v", got)
			}
		})
	}
}

func TestGrepIgnorePolicy(t *testing.T) {
	logs, tables := []string{"*.log"}, []string{"*.tbl"}
	legacy := []schema.Message{{Role: schema.RoleSystem, Content: "Review.\nConfigured file exclusions (apply to diffs and all file tools): [\"*.log\"]\n\nRespond in Chinese."}}
	both := BuildInitial(nil, "Respond in Chinese.\nUse concise language.", logs, tables)
	tests := []struct {
		name       string
		messages   []schema.Message
		ignore     []string
		grepIgnore []string
		want       bool
	}{
		{"legacy unchanged", legacy, logs, nil, true},
		{"legacy with grep exclusion added", legacy, logs, tables, false},
		{"both unchanged", both, logs, tables, true},
		{"grep exclusion removed", both, logs, nil, false},
		{"grep exclusion changed", both, logs, logs, false},
		{"global and grep exclusions swapped", both, tables, logs, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := MatchesIgnorePolicy(tt.messages, tt.ignore, tt.grepIgnore); got != tt.want {
				t.Fatalf("MatchesIgnorePolicy() = %v, want %v", got, tt.want)
			}
		})
	}
}
