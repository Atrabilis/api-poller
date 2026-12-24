package main

// End-to-end tests of the postgres_readings output: the real binary writes
// the same run to the api_samples table and to a readings table created from
// sql/readings/readings.sql, as when both outputs run in parallel.

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// createReadingsTables creates the readings and maps tables of
// sql/readings/readings.sql in the test schema.
func (e *apiE2E) createReadingsTables(t *testing.T) string {
	t.Helper()
	ddl, err := os.ReadFile(filepath.Join("..", "..", "sql", "readings", "readings.sql"))
	if err != nil {
		t.Fatal(err)
	}
	schema, _, _ := strings.Cut(e.table, ".")
	sql := strings.ReplaceAll(string(ddl), "CREATE SCHEMA IF NOT EXISTS bronze;", "")
	sql = strings.ReplaceAll(sql, "bronze.", schema+".")
	if _, err := e.conn.Exec(context.Background(), sql); err != nil {
		t.Fatalf("create readings tables: %v", err)
	}
	return schema
}

// readingsConfig is e.config with a postgres_readings output next to the
// timescaledb one. portEnv and table let a test point it somewhere broken.
func (e *apiE2E) readingsConfig(t *testing.T, portEnv, table, inputs string) string {
	t.Helper()
	schema, samplesTable, _ := strings.Cut(e.table, ".")
	cfg := fmt.Sprintf(`readings:
  source: io_modules
  plant: site
  raw: true
storage:
  outputs:
    - name: remote_samples
      type: timescaledb
      timescaledb:
        host_env: E2E_PG_HOST
        port_env: E2E_PG_PORT
        user_env: E2E_PG_USER
        password_env: E2E_PG_PASSWORD
        database_env: E2E_PG_DB
        schema: %s
        table: %s
    - name: local_readings
      type: postgres_readings
      postgres_readings:
        host_env: E2E_PG_HOST
        port_env: %s
        user_env: E2E_PG_USER
        password_env: E2E_PG_PASSWORD
        database_env: E2E_PG_DB
        schema: %s
        table: %s
inputs:
%s`, schema, samplesTable, portEnv, schema, table, inputs)
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestE2EReadingsWritesOneRowPerInputAndPoll(t *testing.T) {
	e := setupAPIE2E(t)
	schema := e.createReadingsTables(t)
	devices := fakeDevices(t)
	configPath := e.readingsConfig(t, "E2E_PG_PORT", "readings",
		soltecInput("site_tracker_1", devices.URL)+moxaInput("site_io_1", devices.URL))

	for run := 1; run <= 2; run++ {
		if out, err := e.run(t, configPath); err != nil {
			t.Fatalf("run %d failed: %v\n%s", run, err, out)
		}
	}
	ctx := context.Background()

	// Both outputs got both runs: 5 samples per run in api_samples, one row per
	// input and run in readings.
	var samples int
	if err := e.conn.QueryRow(ctx, "SELECT count(*) FROM "+e.table).Scan(&samples); err != nil {
		t.Fatal(err)
	}
	if samples != 10 {
		t.Fatalf("api_samples has %d rows, want 10", samples)
	}

	rows, err := e.conn.Query(ctx, `SELECT device, count(*), count(DISTINCT ts), min(source), min(plant), min(subdevice), min(record_key),
		min(protocol), min(payload->'meta'->>'url'), min(convert_from(raw, 'UTF8')), count(DISTINCT map_hash), min(map_hash),
		min(collector_version), bool_and(tags IS NULL), min(payload::text)
		FROM `+schema+`.readings GROUP BY device ORDER BY device`)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		device                         string
		n, distinctTS, distinctMap     int
		source, plant, subdevice, rkey string
		protocol, url, raw, mapHash    string
		version, payload               string
		tagsNull                       bool
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.device, &r.n, &r.distinctTS, &r.source, &r.plant, &r.subdevice, &r.rkey, &r.protocol, &r.url, &r.raw,
			&r.distinctMap, &r.mapHash, &r.version, &r.tagsNull, &r.payload); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	rows.Close()
	if len(got) != 2 {
		t.Fatalf("expected rows of 2 inputs, got %+v", got)
	}
	io, tracker := got[0], got[1]
	for _, r := range got {
		if r.n != 2 || r.distinctTS != 2 || r.source != "io_modules" || r.plant != "site" || r.subdevice != "" || r.rkey != "" ||
			r.protocol != "http" || r.distinctMap != 1 || !strings.HasPrefix(r.mapHash, "m1:") || r.version == "" || !r.tagsNull {
			t.Errorf("unexpected rows of %s: %+v", r.device, r)
		}
	}
	if io.device != "site_io_1" || !strings.HasSuffix(io.url, "/api/slot/0/io/ai") ||
		io.raw != `{"io":{"ai":[{"aiIndex":0,"aiValueScaled":5.2},{"aiIndex":1,"aiValueScaled":31.5},{"aiIndex":2,"aiValueScaled":0}]}}` {
		t.Errorf("unexpected Moxa-like rows: %+v", io)
	}
	if tracker.device != "site_tracker_1" || !strings.HasSuffix(tracker.url, "/status.xml?dev=1") || !strings.Contains(tracker.raw, "<roll>12.5</roll>") {
		t.Errorf("unexpected tracker rows: %+v", tracker)
	}

	// Fields hold every metric of the input under its name, after transform.
	var irr, temp, roll float64
	var action string
	var nFields int
	if err := e.conn.QueryRow(ctx, `SELECT (payload->'fields'->>'1RC201(w.m-2)')::float8, (payload->'fields'->>'1RC201(C)')::float8,
		(SELECT count(*) FROM jsonb_object_keys(payload->'fields'))
		FROM `+schema+`.readings WHERE device = 'site_io_1' LIMIT 1`).Scan(&irr, &temp, &nFields); err != nil {
		t.Fatal(err)
	}
	if math.Abs(irr-5.2*150) > 1e-9 || temp != 31.5 || nFields != 2 {
		t.Errorf("Moxa-like fields: irr=%v temp=%v n=%d", irr, temp, nFields)
	}
	if err := e.conn.QueryRow(ctx, `SELECT (payload->'fields'->>'roll(deg)')::float8, payload->'fields'->>'action'
		FROM `+schema+`.readings WHERE device = 'site_tracker_1' LIMIT 1`).Scan(&roll, &action); err != nil {
		t.Fatal(err)
	}
	if roll != 12.5 || action != "TRACK" {
		t.Errorf("tracker fields: roll=%v action=%q", roll, action)
	}

	// Each input's map is stored once, under the hash its rows carry, with
	// the units in the labels and no request details.
	var maps int
	var content string
	if err := e.conn.QueryRow(ctx, "SELECT count(*) FROM "+schema+".maps").Scan(&maps); err != nil {
		t.Fatal(err)
	}
	if err := e.conn.QueryRow(ctx, "SELECT content::text FROM "+schema+".maps WHERE map_hash = $1 AND source = 'io_modules'", io.mapHash).Scan(&content); err != nil {
		t.Fatalf("map %s of site_io_1 not stored: %v", io.mapHash, err)
	}
	if maps != 2 || !strings.Contains(content, `"unit": "w.m-2"`) || strings.Contains(content, "127.0.0.1") || strings.Contains(content, "Accept") {
		t.Errorf("maps = %d, content of site_io_1 = %s", maps, content)
	}
}

// A readings output that is down must not cost the other output its rows:
// they are written, and the run fails so cursors do not advance.
func TestE2EReadingsOutputDownKeepsTheOtherOutput(t *testing.T) {
	e := setupAPIE2E(t)
	e.createReadingsTables(t)
	devices := fakeDevices(t)
	closed := strings.TrimPrefix(closedURL(t), "http://127.0.0.1:")
	e.env = append(e.env, "E2E_PG_PORT_CLOSED="+closed)
	configPath := e.readingsConfig(t, "E2E_PG_PORT_CLOSED", "readings", moxaInput("site_io_1", devices.URL))

	out, err := e.run(t, configPath)
	if err == nil {
		t.Fatalf("expected a non-zero exit with the readings output down\n%s", out)
	}
	if !strings.Contains(out, `write storage: writer "local_readings": output was not reachable`) {
		t.Fatalf("expected the readings output to be reported\n%s", out)
	}
	var n int
	if err := e.conn.QueryRow(context.Background(), "SELECT count(*) FROM "+e.table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("expected the 2 samples in the other output, got %d\n%s", n, out)
	}
}

// A readings table that does not meet the contract is reported when the run
// starts; the other output still gets the samples.
func TestE2EReadingsTableMissingKeepsTheOtherOutput(t *testing.T) {
	e := setupAPIE2E(t)
	devices := fakeDevices(t)
	configPath := e.readingsConfig(t, "E2E_PG_PORT", "no_such_table", moxaInput("site_io_1", devices.URL))

	out, err := e.run(t, configPath)
	if err == nil {
		t.Fatalf("expected a non-zero exit with the readings table missing\n%s", out)
	}
	if !strings.Contains(out, `init storage: output "local_readings"`) || !strings.Contains(out, "does not exist") {
		t.Fatalf("expected the missing table to be reported\n%s", out)
	}
	var n int
	if err := e.conn.QueryRow(context.Background(), "SELECT count(*) FROM "+e.table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("expected the 2 samples in the other output, got %d\n%s", n, out)
	}
}
