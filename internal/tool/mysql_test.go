package tool

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

func TestRenderMySQLRows(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tt := range []struct {
		name  string
		query string
		limit int
		want  string
	}{
		{"null and empty string", `SELECT NULL AS a, '' AS b`, 1, "columns: [\"a\",\"b\"]\n[null,\"\"]"},
		{"binary", `SELECT x'FF00' AS payload`, 1, `[{"base64":"/wA="}]`},
		{"no matches", `SELECT 1 WHERE 0`, 1, "[no matching rows]"},
		{"more rows", `SELECT 1 UNION ALL SELECT 2`, 1, "[\"1\"]\n[truncated:"},
		{"oversized first row", `SELECT hex(zeroblob(65536)) AS payload`, 2, "columns: [\"payload\"]\n[truncated:"},
		{"JSON escaping exceeds budget", `SELECT replace(hex(zeroblob(1400)), '0', char(1)) AS payload`, 2, "columns: [\"payload\"]\n[truncated:"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rows, err := db.Query(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			got, err := renderMySQLRows(rows, tt.limit)
			if err != nil || len(got) > maxMySQLOutputBytes || !strings.Contains(got, tt.want) {
				t.Fatalf("size=%d err=%v output %.180s", len(got), err, got)
			}
		})
	}
}

func TestMySQLSourceIdentity(t *testing.T) {
	const original = "reader:private-password@/game"
	first, err := NewMySQLTool(map[string]MySQLSource{"game": {DSN: original, Description: "levels"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, dsn, purpose string
		same               bool
	}{
		{"same source", original, "levels", true},
		{"password rotation", "reader:rotated@/game", "levels", true},
		{"different database", "reader:rotated@/another", "levels", false},
		{"different purpose", original, "rewards", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			other, err := NewMySQLTool(map[string]MySQLSource{"game": {DSN: tt.dsn, Description: tt.purpose}})
			if err != nil {
				t.Fatal(err)
			}
			if (first.PolicyKey() == other.PolicyKey()) != tt.same {
				t.Fatalf("unexpected policy key for %s", tt.name)
			}
			def, err := json.Marshal(other.Definition())
			if err != nil || strings.Contains(string(def), tt.dsn) || strings.Contains(string(def), "private-password") {
				t.Fatal("tool definition did not isolate connection settings")
			}
		})
	}
}
