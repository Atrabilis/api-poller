// Package readings writes rows to a PostgreSQL table with the readings layout
// documented in sql/readings/readings.sql: one row per device, subdevice,
// timestamp and record key, keyed by
// (source, plant, device, subdevice, ts, record_key), with the values in a
// JSON payload. It knows nothing about where the values come from: callers
// build the rows.
//
// The same package exists in github.com/Atrabilis/file-collector, which
// implements the same contract; keep the two in step until they move to a
// shared module.
package readings

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// KeyColumns identify a row; the table needs a primary key or unique index on
// exactly these columns for the upsert.
var KeyColumns = []string{"source", "plant", "device", "subdevice", "ts", "record_key"}

// optionalColumns are written when the table has them and skipped when it
// does not.
var optionalColumns = []string{"protocol", "tags", "raw", "collector_version", "map_hash"}

// comparedColumns decide whether a row that already exists changed. A row that
// is read again with the same content (a replayed line, a payload read again) is
// left as it is, so ingested_at keeps the time of the last real change.
// collector_version is not compared: it records the version that wrote the
// values the row holds.
var comparedColumns = map[string]bool{"payload": true, "protocol": true, "tags": true, "raw": true, "map_hash": true}

// maxParameters is PostgreSQL's limit of bind parameters per statement.
const maxParameters = 65535

// Reading is one row of the readings table.
type Reading struct {
	Source           string
	Plant            string
	Device           string
	Subdevice        string
	Timestamp        time.Time
	RecordKey        string
	Protocol         string
	Tags             map[string]string
	Fields           map[string]any
	Meta             map[string]any
	Raw              []byte
	CollectorVersion string
	MapHash          string
}

// Table is a readings table whose layout has been checked.
type Table struct {
	target        string   // quoted schema.table
	columns       []string // insert columns, in argument order
	hasIngestedAt bool
	// Skipped lists the optional columns the table does not have; they are
	// not written.
	Skipped []string
}

// Target returns the quoted schema.table name.
func (t *Table) Target() string { return t.target }

type columnInfo struct {
	notNull    bool
	hasDefault bool
}

// Prepare checks schema.table against the readings contract:
//   - required: the six key columns, payload, and a primary key or unique
//     index on exactly the key columns;
//   - optional: protocol, tags, raw, collector_version, map_hash and
//     ingested_at; a missing one is not written (see Table.Skipped);
//   - any other column must be nullable or have a default.
//
// A table that does not meet it is an error.
func Prepare(ctx context.Context, db *sql.DB, schema, table string) (*Table, error) {
	t := &Table{target: pgx.Identifier{schema, table}.Sanitize()}

	cols, err := tableColumns(ctx, db, schema, table)
	if err != nil {
		return nil, fmt.Errorf("reading the layout of %s: %w", t.target, err)
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("table %s does not exist (see sql/readings/readings.sql)", t.target)
	}

	required := append(append([]string(nil), KeyColumns...), "payload")
	var missing []string
	for _, c := range required {
		if _, ok := cols[c]; !ok {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("table %s lacks required columns %s (see sql/readings/readings.sql)", t.target, strings.Join(missing, ", "))
	}

	known := map[string]bool{"payload": true, "ingested_at": true}
	for _, c := range KeyColumns {
		known[c] = true
	}
	for _, c := range optionalColumns {
		known[c] = true
	}
	var blocking []string
	for name, info := range cols {
		if !known[name] && info.notNull && !info.hasDefault {
			blocking = append(blocking, name)
		}
	}
	if len(blocking) > 0 {
		sort.Strings(blocking)
		return nil, fmt.Errorf("table %s has NOT NULL columns without default that this output does not fill: %s", t.target, strings.Join(blocking, ", "))
	}

	ok, err := hasUniqueKey(ctx, db, schema, table, KeyColumns)
	if err != nil {
		return nil, fmt.Errorf("reading the indexes of %s: %w", t.target, err)
	}
	if !ok {
		return nil, fmt.Errorf("table %s has no primary key or unique index on (%s)", t.target, strings.Join(KeyColumns, ", "))
	}

	t.columns = append([]string(nil), required...)
	for _, c := range optionalColumns {
		if _, ok := cols[c]; ok {
			t.columns = append(t.columns, c)
		} else {
			t.Skipped = append(t.Skipped, c)
		}
	}
	_, t.hasIngestedAt = cols["ingested_at"]
	return t, nil
}

func tableColumns(ctx context.Context, db *sql.DB, schema, table string) (map[string]columnInfo, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT a.attname, a.attnotnull, a.atthasdef
		  FROM pg_attribute a
		  JOIN pg_class c ON c.oid = a.attrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p')
		   AND a.attnum > 0 AND NOT a.attisdropped`, schema, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]columnInfo{}
	for rows.Next() {
		var name string
		var info columnInfo
		if err := rows.Scan(&name, &info.notNull, &info.hasDefault); err != nil {
			return nil, err
		}
		cols[name] = info
	}
	return cols, rows.Err()
}

// hasUniqueKey reports whether the table has a unique index (or primary key)
// on exactly cols, which ON CONFLICT (cols) needs. On a partitioned table the
// index is the parent's partitioned index.
func hasUniqueKey(ctx context.Context, db *sql.DB, schema, table string, cols []string) (bool, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT string_agg(a.attname::text, ',' ORDER BY a.attname)
		  FROM pg_index i
		  JOIN pg_class c ON c.oid = i.indrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		  JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
		 WHERE n.nspname = $1 AND c.relname = $2 AND i.indisunique AND i.indpred IS NULL
		 GROUP BY i.indexrelid`, schema, table)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	want := append([]string(nil), cols...)
	sort.Strings(want)
	for rows.Next() {
		var got string
		if err := rows.Scan(&got); err != nil {
			return false, err
		}
		if got == strings.Join(want, ",") {
			return true, nil
		}
	}
	return false, rows.Err()
}

// Execer runs a statement: a *sql.DB, *sql.Tx or *sql.Conn.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Upsert writes rows in statements of at most batchSize rows and returns how
// many rows were inserted or changed. A row whose key exists is replaced when
// its content differs (the last value wins) and left untouched otherwise.
// Rows with the same key in one call are written once, with the last one's
// values.
func (t *Table) Upsert(ctx context.Context, ex Execer, rows []Reading, batchSize int) (int64, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	rows = dedupe(rows)

	maxRows := maxParameters / len(t.columns)
	if batchSize <= 0 || batchSize > maxRows {
		batchSize = maxRows
	}

	var written int64
	for start := 0; start < len(rows); start += batchSize {
		end := min(start+batchSize, len(rows))
		chunk := rows[start:end]
		args := make([]any, 0, len(chunk)*len(t.columns))
		for _, r := range chunk {
			a, err := t.args(r)
			if err != nil {
				return written, fmt.Errorf("%s/%s/%s at %s: %w", r.Plant, r.Device, r.Subdevice, r.Timestamp.UTC().Format(time.RFC3339), err)
			}
			args = append(args, a...)
		}
		res, err := ex.ExecContext(ctx, t.insertSQL(len(chunk)), args...)
		if err != nil {
			return written, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

// dedupe keeps one row per key, with the values of the last one and the
// position of the first. ON CONFLICT cannot touch a row twice in a statement.
func dedupe(rows []Reading) []Reading {
	index := make(map[string]int, len(rows))
	out := make([]Reading, 0, len(rows))
	for _, r := range rows {
		k := strings.Join([]string{r.Source, r.Plant, r.Device, r.Subdevice, r.Timestamp.UTC().Format(time.RFC3339Nano), r.RecordKey}, "\x00")
		if i, ok := index[k]; ok {
			out[i] = r
			continue
		}
		index[k] = len(out)
		out = append(out, r)
	}
	return out
}

func (t *Table) insertSQL(rowCount int) string {
	insertCols := append([]string(nil), t.columns...)
	if t.hasIngestedAt {
		insertCols = append(insertCols, "ingested_at")
	}

	groups := make([]string, 0, rowCount)
	n := 1
	for range rowCount {
		values := make([]string, 0, len(insertCols))
		for range t.columns {
			values = append(values, fmt.Sprintf("$%d", n))
			n++
		}
		if t.hasIngestedAt {
			values = append(values, "now()")
		}
		groups = append(groups, "("+strings.Join(values, ", ")+")")
	}

	isKey := map[string]bool{}
	for _, c := range KeyColumns {
		isKey[c] = true
	}
	var set, current, incoming []string
	for _, c := range t.columns {
		if isKey[c] {
			continue
		}
		set = append(set, c+" = EXCLUDED."+c)
		if comparedColumns[c] {
			current = append(current, "t."+c)
			incoming = append(incoming, "EXCLUDED."+c)
		}
	}
	if t.hasIngestedAt {
		set = append(set, "ingested_at = now()")
	}
	return fmt.Sprintf("INSERT INTO %s AS t (%s) VALUES %s ON CONFLICT (%s) DO UPDATE SET %s WHERE (%s) IS DISTINCT FROM (%s)",
		t.target, strings.Join(insertCols, ", "), strings.Join(groups, ", "),
		strings.Join(KeyColumns, ", "), strings.Join(set, ", "),
		strings.Join(current, ", "), strings.Join(incoming, ", "))
}

// args returns the insert arguments of r, in t.columns order.
func (t *Table) args(r Reading) ([]any, error) {
	payloadJSON, err := Payload(r)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(t.columns))
	for _, c := range t.columns {
		switch c {
		case "source":
			out = append(out, r.Source)
		case "plant":
			out = append(out, r.Plant)
		case "device":
			out = append(out, r.Device)
		case "subdevice":
			out = append(out, r.Subdevice)
		case "ts":
			out = append(out, r.Timestamp.UTC())
		case "record_key":
			out = append(out, r.RecordKey)
		case "payload":
			out = append(out, string(payloadJSON))
		case "protocol":
			out = append(out, nullIfEmpty(r.Protocol))
		case "tags":
			if len(r.Tags) == 0 {
				out = append(out, nil)
				continue
			}
			tagsJSON, err := json.Marshal(r.Tags)
			if err != nil {
				return nil, fmt.Errorf("encoding tags: %w", err)
			}
			out = append(out, string(tagsJSON))
		case "raw":
			if len(r.Raw) == 0 {
				out = append(out, nil)
			} else {
				out = append(out, r.Raw)
			}
		case "collector_version":
			out = append(out, nullIfEmpty(r.CollectorVersion))
		case "map_hash":
			out = append(out, nullIfEmpty(r.MapHash))
		}
	}
	return out, nil
}

// Payload encodes the payload column: {"fields": {...}, "meta": {...}}, with
// meta left out when empty.
func Payload(r Reading) ([]byte, error) {
	fields := make(map[string]any, len(r.Fields))
	for k, v := range r.Fields {
		fields[k] = NormalizeValue(v)
	}
	payload := map[string]any{"fields": fields}
	if len(r.Meta) > 0 {
		payload["meta"] = r.Meta
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encoding payload: %w", err)
	}
	return b, nil
}

// NormalizeValue makes a value JSON-safe: NaN and infinities become the
// strings PostgreSQL reads as double precision ("NaN", "Infinity",
// "-Infinity"), whole floats become integers and times are written in UTC.
func NormalizeValue(v any) any {
	switch x := v.(type) {
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case math.IsInf(x, 1):
			return "Infinity"
		case math.IsInf(x, -1):
			return "-Infinity"
		}
		if x == math.Trunc(x) && x >= math.MinInt64 && x < math.MaxInt64 {
			return int64(x)
		}
		return x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	default:
		return v
	}
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
