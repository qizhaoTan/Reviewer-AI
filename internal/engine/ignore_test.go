package engine

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qizhaoTan/Reviewer-AI/internal/gitdiff"
	"github.com/qizhaoTan/Reviewer-AI/internal/schema"
	"github.com/qizhaoTan/Reviewer-AI/internal/store"
)

func TestResumeToolPolicy(t *testing.T) {
	tests := []struct {
		name         string
		old, current Deps
		status       store.RunStatus
		reuse        bool
	}{
		{"same", Deps{Ignore: []string{"*.log"}}, Deps{Ignore: []string{"*.log"}}, store.StatusCompleted, true},
		{"added", Deps{}, Deps{Ignore: []string{"*.log"}}, store.StatusCompleted, false},
		{"removed", Deps{Ignore: []string{"*.log"}}, Deps{}, store.StatusCompleted, false},
		{"changed", Deps{Ignore: []string{"*.log"}}, Deps{Ignore: []string{"*.tmp"}}, store.StatusCompleted, false},
		{"matching grep policy resumes", Deps{GrepIgnore: []string{"*.tbl"}}, Deps{GrepIgnore: []string{"*.tbl"}}, store.StatusInProgress, true},
		{"new grep policy discards old grep history", Deps{}, Deps{GrepIgnore: []string{"*.tbl"}}, store.StatusInProgress, false},
		{"new grep policy invalidates completed reviews", Deps{}, Deps{GrepIgnore: []string{"*.tbl"}}, store.StatusCompleted, false},
		{"legacy review without MySQL is reusable", Deps{}, Deps{}, store.StatusCompleted, true},
		{"first enabling MySQL invalidates completed reviews", Deps{}, Deps{MySQLPolicy: "config-v1"}, store.StatusCompleted, false},
		{"same MySQL sources resume", Deps{MySQLPolicy: "config-v1"}, Deps{MySQLPolicy: "config-v1"}, store.StatusInProgress, true},
		{"changing MySQL sources discards old results", Deps{MySQLPolicy: "config-v1"}, Deps{MySQLPolicy: "config-v2"}, store.StatusInProgress, false},
		{"disabling MySQL discards old results", Deps{MySQLPolicy: "config-v1"}, Deps{}, store.StatusInProgress, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := store.New(filepath.Join(t.TempDir(), "runs.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			snapshot := []gitdiff.Change{{Status: "M", Path: "keep.go", Patch: "patch"}}
			tt.old.Store = db
			tt.current.Store = db
			old, err := resumeOrStartRun(ctx, tt.old, "repo#main", "", snapshot)
			if err != nil {
				t.Fatal(err)
			}
			old.Status = tt.status
			old.Messages = append(old.Messages, schema.Message{Role: schema.RoleUser, ToolCallID: "old-tool", Content: "prior tool result"})
			if err := db.SaveRun(ctx, *old); err != nil {
				t.Fatal(err)
			}
			current, err := resumeOrStartRun(ctx, tt.current, "repo#main", "", snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if (current.ID == old.ID) != tt.reuse {
				t.Fatalf("reuse=%v want %v", current.ID == old.ID, tt.reuse)
			}
			if !tt.current.matchesToolPolicy(current.Messages) {
				t.Fatal("new policy missing")
			}
			if !tt.reuse {
				for _, m := range current.Messages {
					if m.ToolCallID == "old-tool" {
						t.Fatal("new review replays the old tool result")
					}
				}
				inter := Interactive{Deps: tt.current}
				if _, err := inter.Reply(ctx, old.ID, "f1", "check"); err == nil || !strings.Contains(err.Error(), "start a new review") {
					t.Fatalf("unexpected reply error: %v", err)
				}
				if _, err := inter.Rereview(ctx, old.ID); err == nil || !strings.Contains(err.Error(), "start a new review") {
					t.Fatalf("unexpected re-review error: %v", err)
				}
			}
		})
	}
}
