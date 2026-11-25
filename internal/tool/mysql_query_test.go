package tool

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestBuildMySQLQuery(t *testing.T) {
	const tables = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = CAST(DATABASE() AS BINARY)"
	const columns = "SELECT COLUMN_NAME, COLUMN_TYPE, COLUMN_KEY, COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = CAST(DATABASE() AS BINARY) AND TABLE_NAME = CAST(? AS BINARY)"
	for _, tt := range []struct {
		name, fields, sql string
		args              []any
		limit             int
	}{
		{"list all tables", `"operation":"list_tables"`, tables + " ORDER BY TABLE_NAME LIMIT ?", []any{11}, 10},
		{"literal substring", `"operation":"list_tables","table":"base_%","limit":1`, tables + " AND LOCATE(?, TABLE_NAME) > 0 ORDER BY TABLE_NAME LIMIT ?", []any{"base_%", 2}, 1},
		{"describe table", `"operation":"describe_table","table":"level"`, columns + " ORDER BY ORDINAL_POSITION LIMIT ?", []any{"level", 11}, 10},
		{"specific columns", `"operation":"describe_table","table":"level","columns":["id","exp"],"limit":50`, columns + " AND COLUMN_NAME IN (?, ?) ORDER BY ORDINAL_POSITION LIMIT ?", []any{"level", "id", "exp", 51}, 50},
		{"bounded projection retaining column names", `"operation":"select","table":"order","columns":["等级","exp"]`, "SELECT LEFT(`等级`, 16385) AS `等级`, LEFT(`exp`, 16385) AS `exp` FROM `order` LIMIT ?", []any{11}, 10},
		{"comparison operators and bound values", `"operation":"select","table":"level","columns":["exp"],"filters":[
			{"column":"id","op":"gte","value":350},{"column":"id","op":"lt","value":400},
			{"column":"id","op":"lte","value":18446744073709551615},{"column":"exp","op":"gt","value":0.125},
			{"column":"name","op":"eq","value":"O'Brien"},{"column":"active","op":"ne","value":false}
		],"limit":5`,
			"SELECT LEFT(`exp`, 16385) AS `exp` FROM `level` WHERE `id` >= ? AND `id` < ? AND `id` <= ? AND `exp` > ? AND `name` = ? AND `active` <> ? LIMIT ?",
			[]any{int64(350), int64(400), uint64(18446744073709551615), "0.125", "O'Brien", false, 6}, 5},
		{"null predicates", `"operation":"select","table":"level","columns":["id"],"filters":[{"column":"start","op":"eq","value":null},{"column":"end","op":"ne","value":null}]`,
			"SELECT LEFT(`id`, 16385) AS `id` FROM `level` WHERE `start` IS NULL AND `end` IS NOT NULL LIMIT ?", []any{11}, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := json.RawMessage(`{"source":"game",` + tt.fields + "}")
			q, err := buildMySQLQuery(raw)
			if err != nil {
				t.Fatal(err)
			}
			if q.Source != "game" || q.SQL != tt.sql || q.Limit != tt.limit || !reflect.DeepEqual(q.Args, tt.args) {
				t.Errorf("query = %+v, want source game, SQL %q, args %#v and limit %d", q, tt.sql, tt.args, tt.limit)
			}
		})
	}
}

func TestBuildMySQLQueryRejectsInvalidInput(t *testing.T) {
	const list = `{"source":"game","operation":"list_tables"`
	const selectTable = `{"source":"game","operation":"select","table":"level"`
	const filter = selectTable + `,"columns":["id"],"filters":[`
	for _, tt := range []struct {
		name, raw, problem string
	}{
		{"malformed JSON", `{`, "JSON object"},
		{"two objects", list + `}{}`, "JSON object"},
		{"non-object", `[]`, "JSON object"},
		{"null object", `null`, "JSON object"},
		{"missing source", `{"operation":"list_tables"}`, "source"},
		{"blank source", `{"operation":"list_tables","source":" "}`, "source"},
		{"missing operation", `{"source":"game"}`, "operation"},
		{"unknown operation", `{"source":"game","operation":"update"}`, "operation"},
		{"raw SQL field", list + `,"sql":"SELECT 1"}`, "unknown"},
		{"null limit", list + `,"limit":null}`, "limit"},
		{"string limit", list + `,"limit":"2"}`, "limit"},
		{"fractional limit", list + `,"limit":2.5}`, "limit"},
		{"nonpositive limit", list + `,"limit":0}`, "limit"},
		{"oversized limit", list + `,"limit":51}`, "limit"},
		{"irrelevant columns", list + `,"columns":["name"]}`, "list_tables"},
		{"irrelevant filters", list + `,"filters":[]}`, "filters"},
		{"missing table", `{"source":"game","operation":"describe_table"}`, "table"},
		{"qualified table", `{"source":"game","operation":"describe_table","table":"other.level"}`, "table"},
		{"missing columns", selectTable + "}", "columns"},
		{"empty columns", selectTable + `,"columns":[]}`, "columns"},
		{"too many columns", selectTable + `,"columns":[` + strings.Repeat(`"id",`, 20) + `"extra"]}`, "columns"},
		{"column wildcard", selectTable + `,"columns":["*"]}`, "column"},
		{"column expression", selectTable + `,"columns":["SUM(exp)"]}`, "column"},
		{"oversized identifier", selectTable + `,"columns":["` + strings.Repeat("a", 65) + `"]}`, "column"},
		{"null filters", selectTable + `,"columns":["id"],"filters":null}`, "filters"},
		{"unknown filter field", filter + `{"column":"exp","op":"lt","value":10,"other":false}]}`, "unknown field"},
		{"qualified filter column", filter + `{"column":"x.id","op":"eq","value":1}]}`, "column"},
		{"unknown operator", filter + `{"column":"id","op":"LIKE","value":1}]}`, "op"},
		{"missing filter value", filter + `{"column":"id","op":"eq"}]}`, "value"},
		{"non-scalar filter value", filter + `{"column":"id","op":"eq","value":[]}]}`, "value"},
		{"ordered null comparison", filter + `{"column":"id","op":"gt","value":null}]}`, "null"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q, err := buildMySQLQuery(json.RawMessage(tt.raw))
			if err == nil || !strings.Contains(err.Error(), tt.problem) || q.SQL != "" {
				t.Fatalf("got query %+v, error %v; want rejection mentioning %q", q, err, tt.problem)
			}
		})
	}
}
