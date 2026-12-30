package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testInputs = `inputs:
  - name: io_a
    request:
      url: http://127.0.0.1/api/slot/0/io/ai
    response:
      items_path: $.io.ai
    metrics:
      - name: v0
        value_path: $.aiValueScaled
        where: [{path: $.aiIndex, equals: 0}]
      - name: v1
        value_path: $.aiValueScaled
        where: [{path: $.aiIndex, equals: 1}]
`

const readingsOutput = `storage:
  outputs:
    - name: local_bronze
      type: postgres_readings
      postgres_readings:
        host_env: H
        port_env: P
        user_env: U
        password_env: W
        database_env: D
`

func load(t *testing.T, yaml string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestPostgresReadingsOutputDefaults(t *testing.T) {
	cfg, err := load(t, "readings: {source: io_modules, plant: site, raw: true}\n"+readingsOutput+testInputs)
	if err != nil {
		t.Fatal(err)
	}
	pr := cfg.Storage.Outputs[0].PostgresReadings
	if pr.Schema != "bronze" || pr.Table != "readings" || pr.MapsTable != "maps" || pr.SSLMode != "disable" {
		t.Fatalf("defaults not applied: %+v", pr)
	}
	if cfg.Readings.Source != "io_modules" || cfg.Readings.Plant != "site" || !cfg.Readings.Raw {
		t.Fatalf("readings = %+v", cfg.Readings)
	}
}

func TestPostgresReadingsOutputValidation(t *testing.T) {
	cases := []struct {
		name, yaml, want string
	}{
		{"missing source", "readings: {plant: site}\n" + readingsOutput + testInputs, "readings.source"},
		{"source with uppercase", "readings: {source: IO-modules, plant: site}\n" + readingsOutput + testInputs, "readings.source"},
		{"missing plant", "readings: {source: io_modules}\n" + readingsOutput + testInputs, "readings.plant"},
		{"missing env key", "readings: {source: io_modules, plant: site}\n" + strings.Replace(readingsOutput, "        database_env: D\n", "", 1) + testInputs, "requires database_env"},
		{"duplicate metric", "readings: {source: io_modules, plant: site}\n" + readingsOutput + strings.Replace(testInputs, "name: v1", "name: v0", 1), `metric "v0" twice`},
		{"unknown type", strings.Replace(readingsOutput, "type: postgres_readings", "type: kafka", 1) + testInputs, `unsupported type "kafka"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := load(t, c.yaml)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected an error containing %q, got %v", c.want, err)
			}
		})
	}
}

func TestReadingsSettingsOnlyRequiredByAnEnabledOutput(t *testing.T) {
	disabled := strings.Replace(readingsOutput, "type: postgres_readings\n", "type: postgres_readings\n      enabled: false\n", 1)
	if _, err := load(t, disabled+strings.Replace(testInputs, "name: v1", "name: v0", 1)); err != nil {
		t.Fatalf("a disabled postgres_readings output must not require readings settings: %v", err)
	}
	timescale := `storage:
  outputs:
    - name: remote
      type: timescaledb
      timescaledb: {host_env: H, port_env: P, user_env: U, password_env: W, database_env: D, schema: s, table: t}
`
	if _, err := load(t, timescale+testInputs); err != nil {
		t.Fatalf("a timescaledb-only config must load as before: %v", err)
	}
}

func TestRecordValidation(t *testing.T) {
	const good = `
inputs:
  - name: meter_1
    state: {file: /tmp/c.json, initial_value: "2026-01-01T00:00:00Z", overlap: 72h}
    request:
      url: http://h/m?period=__PERIOD__
      periods: {unit: month, layout: "200601"}
    response:
      items_path: $[0].values
      empty_status: [404]
      record: {ts_path: $.utc}
    metrics: [{name: out, value_path: $.out}]
`
	load := func(text string) (Config, error) {
		path := filepath.Join(t.TempDir(), "c.yml")
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return Load(path)
	}
	cfg, err := load(good)
	if err != nil {
		t.Fatal(err)
	}
	in := cfg.Inputs[0]
	if in.Response.Record.TSLayout != time.RFC3339 || in.Response.Record.TSTimezone != "UTC" || in.Request.Periods.Timezone != "UTC" || in.State.Overlap != 72*time.Hour {
		t.Errorf("defaults: %+v %+v %+v", in.Response.Record, in.Request.Periods, in.State)
	}
	for _, c := range []struct{ old, new, want string }{
		{"record: {ts_path: $.utc}", "format: json", "missing cursor_path"},
		{"ts_path: $.utc", "ts_layout: x", "missing ts_path"},
		{"unit: month", "unit: year", "must be day or month"},
		{"period=__PERIOD__", "period=202601", "is not in request.url"},
		{`"2026-01-01T00:00:00Z"`, `"0"`, "must be an RFC 3339 time"},
		{"overlap: 72h", "overlap: -1h", "cannot be negative"},
		{"overlap: 72h", "cursor_path: $.id", "cannot be used with response.record"},
		{"items_path: $[0].values", "format: json", "needs response.items_path"},
		{`layout: "200601"`, `layout: "200601", timezone: Nowhere/None`, "periods.timezone"},
	} {
		_, err := load(strings.Replace(good, c.old, c.new, 1))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s -> %s: err = %v, want %q", c.old, c.new, err, c.want)
		}
	}
	stateless := strings.Replace(strings.Replace(good, "record: {ts_path: $.utc}", "format: json", 1), "    state:", "    # state:", 1)
	if _, err := load(stateless); err == nil || !strings.Contains(err.Error(), "request.periods needs response.record") {
		t.Errorf("periods without record: %v", err)
	}
}
