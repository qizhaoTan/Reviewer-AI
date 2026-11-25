package tool

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/qizhaoTan/Reviewer-AI/internal/schema"
)

type MySQLSource struct {
	Description string
	DSN         string
}

// MySQLTool shares immutable connectors across review stages. Each lookup owns
// its connection and read-only transaction until its rows have been consumed.
type MySQLTool struct {
	connectors   map[string]driver.Connector
	sourceNames  []string
	descriptions string
	policyKey    string
}

func NewMySQLTool(sources map[string]MySQLSource) (*MySQLTool, error) {
	t := &MySQLTool{
		connectors:  make(map[string]driver.Connector, len(sources)),
		sourceNames: slices.Sorted(maps.Keys(sources)),
	}
	descriptions := make(map[string]string, len(sources))
	// Identify data sources for run reuse without storing credentials. Sorting
	// source names keeps the key stable across process restarts.
	var identities [][6]string
	for _, name := range t.sourceNames {
		source := sources[name]
		cfg, err := mysql.ParseDSN(source.DSN)
		if err != nil || cfg.DBName == "" {
			return nil, fmt.Errorf("MySQL source %q: set the configured environment variable to a valid MySQL DSN with a database name", name)
		}
		cfg.MultiStatements = false
		cfg.AllowAllFiles = false
		cfg.InterpolateParams = false
		connector, err := mysql.NewConnector(cfg)
		if err != nil {
			return nil, fmt.Errorf("MySQL source %q: check the DSN settings in its environment variable", name)
		}
		t.connectors[name] = connector
		descriptions[name] = source.Description
		identities = append(identities, [6]string{name, source.Description, cfg.Net, cfg.Addr, cfg.DBName, cfg.User})
	}
	labels, _ := json.Marshal(descriptions)
	t.descriptions = "Choose the source whose purpose fits the configuration you need. Source names and purposes: " + string(labels)
	key, _ := json.Marshal(identities)
	t.policyKey = fmt.Sprintf("%x", sha256.Sum256(key))
	return t, nil
}

func (t *MySQLTool) PolicyKey() string { return t.policyKey }

func (t *MySQLTool) Definition() schema.ToolDefinition {
	return mysqlQueryDefinition(t.sourceNames, t.descriptions)
}

func (t *MySQLTool) Execute(ctx context.Context, _ string, raw json.RawMessage) Result {
	q, err := buildMySQLQuery(raw)
	if err != nil {
		return Result{IsError: true, Output: "mysql_query: " + err.Error()}
	}
	connector, ok := t.connectors[q.Source]
	if !ok {
		return Result{IsError: true, Output: "mysql_query: unknown source. Choose a source listed in the tool definition."}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	db := sql.OpenDB(connector)
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{IsError: true, Output: "mysql_query: could not start a read-only transaction. Check the configured source, connectivity, and account permissions."}
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, q.SQL, q.Args...)
	if err != nil {
		return mysqlQueryError(err)
	}
	defer rows.Close()
	output, err := renderMySQLRows(rows, q.Limit)
	if err != nil {
		return mysqlQueryError(err)
	}
	return Result{Output: output}
}

// Server diagnostics can contain private account or connection details. Only
// report an error code and the action the model can take.
func mysqlQueryError(err error) Result {
	message := "mysql_query: query failed. Check the source and narrow the query before retrying."
	var serverErr *mysql.MySQLError
	if errors.As(err, &serverErr) {
		message = fmt.Sprintf("mysql_query: MySQL error %d. Check list_tables and describe_table on this source, and verify SELECT permissions.", serverErr.Number)
	}
	return Result{IsError: true, Output: message}
}

const maxMySQLOutputBytes = 16 * 1024

func renderMySQLRows(rows *sql.Rows, limit int) (string, error) {
	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(columns)
	if err != nil {
		return "", err
	}
	const truncated = "\n[truncated: narrow the filters or select fewer or smaller columns]"
	var out strings.Builder
	out.WriteString("columns: ")
	out.Write(header)
	values := make([]sql.NullString, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	count := 0
	for rows.Next() {
		if count == limit {
			return out.String() + truncated, nil
		}
		if err := rows.Scan(dest...); err != nil {
			return "", err
		}
		row := make([]any, len(columns))
		remaining := maxMySQLOutputBytes - out.Len() - 1 - len(truncated)
		size := 0
		for i, value := range values {
			if !value.Valid {
				continue
			}
			size += len(value.String)
			if size > remaining {
				return out.String() + truncated, nil
			}
			if utf8.ValidString(value.String) {
				row[i] = value.String
			} else {
				row[i] = map[string]string{"base64": base64.StdEncoding.EncodeToString([]byte(value.String))}
			}
		}
		line, err := json.Marshal(row)
		if err != nil {
			return "", err
		}
		if len(line) > remaining {
			return out.String() + truncated, nil
		}
		out.WriteByte('\n')
		out.Write(line)
		count++
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		out.WriteString("\n[no matching rows]")
	}
	return out.String(), nil
}
