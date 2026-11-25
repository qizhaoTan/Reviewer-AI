package tool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/qizhaoTan/Reviewer-AI/internal/schema"
)

const (
	mysqlDefaultRows = 10
	mysqlMaxRows     = 50
	mysqlMaxColumns  = 20
)

var mysqlIdentifier = regexp.MustCompile(`^[\pL\pN_$]{1,64}$`)

func mysqlQueryDefinition(sourceNames []string, sourceDescriptions string) schema.ToolDefinition {
	return schema.ToolDefinition{
		Name:        "mysql_query",
		Description: "Look up data in the MySQL source whose purpose matches the review question. Use list_tables or describe_table when you need to discover names. Use select with explicit columns and filters to retrieve only the values you need.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []any{"source", "operation"},
			"properties": map[string]any{
				"source":    map[string]any{"type": "string", "enum": sourceNames, "description": sourceDescriptions},
				"operation": map[string]any{"type": "string", "enum": []string{"list_tables", "describe_table", "select"}},
				"table":     map[string]any{"type": "string", "description": "An optional literal table-name substring for list_tables. An exact unqualified table name is required for describe_table and select."},
				"columns": map[string]any{
					"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": mysqlMaxColumns,
					"description": "Explicit column names. Required for select. Optional for describe_table to find specific columns.",
				},
				"filters": map[string]any{
					"type": "array", "description": "Optional conditions for select, combined with AND. For a null value use eq or ne.",
					"items": map[string]any{
						"type": "object", "additionalProperties": false, "required": []any{"column", "op", "value"},
						"properties": map[string]any{
							"column": map[string]any{"type": "string"},
							"op":     map[string]any{"type": "string", "enum": []string{"eq", "ne", "lt", "lte", "gt", "gte"}},
							"value":  map[string]any{"type": []string{"string", "number", "boolean", "null"}},
						},
					},
				},
				"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": mysqlMaxRows, "default": mysqlDefaultRows},
			},
		},
	}
}

type mysqlQuery struct {
	Source string
	SQL    string
	Args   []any
	Limit  int
}

type mysqlFilter struct {
	Column string          `json:"column"`
	Op     string          `json:"op"`
	Value  json.RawMessage `json:"value"`
}

func buildMySQLQuery(raw json.RawMessage) (mysqlQuery, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return mysqlQuery{}, fmt.Errorf("invalid mysql_query arguments: provide one JSON object with source and operation")
	}
	var operation, table string
	var columns []string
	var filters []mysqlFilter
	q := mysqlQuery{Limit: mysqlDefaultRows}
	inputs := map[string]any{
		"source": &q.Source, "operation": &operation, "table": &table,
		"columns": &columns, "filters": &filters, "limit": &q.Limit,
	}
	for key, value := range fields {
		target, ok := inputs[key]
		if !ok {
			return mysqlQuery{}, fmt.Errorf("unknown mysql_query field %q: use source, operation, table, columns, filters, or limit", key)
		}
		if bytes.Equal(value, []byte("null")) {
			return mysqlQuery{}, fmt.Errorf("%s cannot be null: omit optional fields or provide the documented value", key)
		}
		dec := json.NewDecoder(bytes.NewReader(value))
		dec.DisallowUnknownFields()
		if err := dec.Decode(target); err != nil {
			return mysqlQuery{}, fmt.Errorf("invalid %s: %w; use the documented mysql_query fields and types", key, err)
		}
	}
	if strings.TrimSpace(q.Source) == "" {
		return mysqlQuery{}, fmt.Errorf("missing source: choose a database name from the source options")
	}
	if q.Limit < 1 || q.Limit > mysqlMaxRows {
		return mysqlQuery{}, fmt.Errorf("invalid limit: use an integer from 1 to %d", mysqlMaxRows)
	}
	if operation == "select" || operation == "describe_table" {
		if !mysqlIdentifier.MatchString(table) {
			return mysqlQuery{}, fmt.Errorf("invalid table: use one unqualified table name of up to 64 letters, digits, underscores or dollar signs")
		}
		if columns != nil || operation == "select" {
			if len(columns) == 0 || len(columns) > mysqlMaxColumns {
				return mysqlQuery{}, fmt.Errorf("invalid columns: specify 1 to %d column names", mysqlMaxColumns)
			}
			for _, col := range columns {
				if !mysqlIdentifier.MatchString(col) {
					return mysqlQuery{}, fmt.Errorf("invalid column: choose a plain column name returned by describe_table")
				}
			}
		}
	}
	if filters != nil && operation != "select" {
		return mysqlQuery{}, fmt.Errorf("filters are only supported by select: omit filters for table discovery")
	}

	switch operation {
	case "list_tables":
		if columns != nil {
			return mysqlQuery{}, fmt.Errorf("list_tables does not take columns: omit columns or use describe_table")
		}
		q.SQL = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = CAST(DATABASE() AS BINARY)"
		if table != "" {
			q.SQL += " AND LOCATE(?, TABLE_NAME) > 0"
			q.Args = append(q.Args, table)
		}
		q.SQL += " ORDER BY TABLE_NAME"
	case "describe_table":
		q.SQL = "SELECT COLUMN_NAME, COLUMN_TYPE, COLUMN_KEY, COLUMN_COMMENT FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = CAST(DATABASE() AS BINARY) AND TABLE_NAME = CAST(? AS BINARY)"
		q.Args = append(q.Args, table)
		if len(columns) > 0 {
			q.SQL += " AND COLUMN_NAME IN (" + strings.Repeat("?, ", len(columns)-1) + "?)"
			for _, col := range columns {
				q.Args = append(q.Args, col)
			}
		}
		q.SQL += " ORDER BY ORDINAL_POSITION"
	case "select":
		// Bound each cell before it crosses the network. Returning one extra
		// character lets the renderer detect oversized values, including BLOBs.
		projection := make([]string, len(columns))
		for i, col := range columns {
			projection[i] = fmt.Sprintf("LEFT(`%s`, %d) AS `%s`", col, maxMySQLOutputBytes+1, col)
		}
		q.SQL = "SELECT " + strings.Join(projection, ", ") + " FROM `" + table + "`"
		var predicates []string
		for _, f := range filters {
			predicate, arg, err := f.predicate()
			if err != nil {
				return mysqlQuery{}, err
			}
			predicates = append(predicates, predicate)
			if arg != nil {
				q.Args = append(q.Args, arg)
			}
		}
		if len(predicates) > 0 {
			q.SQL += " WHERE " + strings.Join(predicates, " AND ")
		}
	default:
		return mysqlQuery{}, fmt.Errorf("unknown operation: use list_tables, describe_table, or select")
	}
	q.SQL += " LIMIT ?"
	q.Args = append(q.Args, q.Limit+1)
	return q, nil
}

var mysqlOperators = map[string]string{"eq": "=", "ne": "<>", "lt": "<", "lte": "<=", "gt": ">", "gte": ">="}

func (f mysqlFilter) predicate() (string, any, error) {
	if !mysqlIdentifier.MatchString(f.Column) {
		return "", nil, fmt.Errorf("invalid filter column: choose a plain column name returned by describe_table")
	}
	op, ok := mysqlOperators[f.Op]
	if !ok {
		return "", nil, fmt.Errorf("invalid filter op: use eq, ne, lt, lte, gt or gte")
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(f.Value))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return "", nil, fmt.Errorf("missing filter value: provide a string, number, boolean or null")
	}
	column := "`" + f.Column + "`"
	switch v := value.(type) {
	case nil:
		switch f.Op {
		case "eq":
			return column + " IS NULL", nil, nil
		case "ne":
			return column + " IS NOT NULL", nil, nil
		}
		return "", nil, fmt.Errorf("invalid comparison to null: use eq or ne")
	case json.Number:
		if n, err := v.Int64(); err == nil {
			value = n
		} else if n, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
			value = n
		} else {
			// Forward decimal text intact instead of rounding it to a Go float64.
			value = v.String()
		}
	case bool, string:
	default:
		return "", nil, fmt.Errorf("invalid filter value: use a string, number, boolean or null")
	}
	return column + " " + op + " ?", value, nil
}
