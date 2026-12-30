package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	// Zone names must resolve on hosts without a time zone database too.
	_ "time/tzdata"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Inputs   []Input        `yaml:"inputs"`
	Storage  StorageConfig  `yaml:"storage"`
	Readings ReadingsConfig `yaml:"readings"`
}

// ReadingsConfig identifies the rows a postgres_readings output writes: one
// row per input and poll, in the source and plant given here. See
// sql/readings/readings.sql for the table.
type ReadingsConfig struct {
	// Source is the data stream the rows belong to: lowercase letters, digits
	// and underscores, as a partitioned table may name partitions after it.
	Source string `yaml:"source"`
	// Plant is the site the inputs are polled at.
	Plant string `yaml:"plant"`
	// Raw stores each response body, as received, in the raw column.
	Raw bool `yaml:"raw"`
}

type Input struct {
	Name     string   `yaml:"name"`
	Request  Request  `yaml:"request"`
	Response Response `yaml:"response"`
	Metrics  []Metric `yaml:"metrics"`
	State    *State   `yaml:"state"`
}

// State configures incremental polling: before the request is built,
// Placeholder is replaced in request.url and request.body with the value
// persisted at File (or InitialValue if File doesn't exist yet). After a
// successful poll, File is updated with the highest value found at
// CursorPath across the extracted items.
//
// With response.record the cursor is the newest record timestamp written, so
// CursorPath is not used and InitialValue is an RFC 3339 time. Records older
// than the cursor minus Overlap are dropped.
type State struct {
	File         string        `yaml:"file"`
	Placeholder  string        `yaml:"placeholder"`
	CursorPath   string        `yaml:"cursor_path"`
	InitialValue string        `yaml:"initial_value"`
	Overlap      time.Duration `yaml:"overlap"`
}

type Request struct {
	Method  string            `yaml:"method"`
	URL     string            `yaml:"url"`
	Timeout time.Duration     `yaml:"timeout"`
	Headers map[string]string `yaml:"headers"`
	Body    string            `yaml:"body"`
	Periods *Periods          `yaml:"periods"`
}

// Periods is for APIs that serve whole calendar periods: the request is made
// once per period between the cursor (minus the overlap) and now, with
// Placeholder replaced in request.url and request.body by the start of the
// period. Without state only the current period is requested.
type Periods struct {
	Placeholder string `yaml:"placeholder"` // default "__PERIOD__"
	Unit        string `yaml:"unit"`        // "day" or "month"
	Layout      string `yaml:"layout"`      // Go time layout of the period start
	Timezone    string `yaml:"timezone"`    // where periods start; default UTC
}

// Location returns the zone the periods are in.
func (p Periods) Location() (*time.Location, error) { return time.LoadLocation(p.Timezone) }

type Response struct {
	Format    string `yaml:"format"`
	ItemsPath string `yaml:"items_path"`
	// EmptyStatus lists the HTTP status codes that mean "no records", for
	// APIs that answer an empty period with an error code. Needs Record.
	EmptyStatus []int   `yaml:"empty_status"`
	Record      *Record `yaml:"record"`
}

// Record makes every item of items_path a row of its own, at the time the
// item carries, instead of one row per poll at the time of the poll.
type Record struct {
	TSPath     string `yaml:"ts_path"`
	TSLayout   string `yaml:"ts_layout"`   // Go time layout; default RFC 3339
	TSTimezone string `yaml:"ts_timezone"` // for layouts without a zone; default UTC
}

// Location returns the zone of timestamps that do not carry one.
func (r Record) Location() (*time.Location, error) { return time.LoadLocation(r.TSTimezone) }

type Metric struct {
	Name      string            `yaml:"name"`
	ValuePath string            `yaml:"value_path"`
	Where     []Condition       `yaml:"where"`
	Transform Transform         `yaml:"transform"`
	Labels    map[string]string `yaml:"labels"`
}

type Condition struct {
	Path   string `yaml:"path"`
	Equals any    `yaml:"equals"`
}

type Transform struct {
	Scale  float64 `yaml:"scale"`
	Offset float64 `yaml:"offset"`
}

type StorageConfig struct {
	Outputs []StorageOutput `yaml:"outputs"`
}

type StorageOutput struct {
	Name             string                        `yaml:"name"`
	Type             string                        `yaml:"type"`
	Enabled          *bool                         `yaml:"enabled,omitempty"`
	Timescaledb      StorageTimescaledbConfig      `yaml:"timescaledb,omitempty"`
	PostgresReadings StoragePostgresReadingsConfig `yaml:"postgres_readings,omitempty"`
}

// IsEnabled reports whether the output is used; outputs are enabled unless
// enabled: false.
func (o StorageOutput) IsEnabled() bool {
	return o.Enabled == nil || *o.Enabled
}

// StoragePostgresReadingsConfig is a PostgreSQL table with the readings
// layout (sql/readings/readings.sql) and, optionally, the table of the maps
// its rows refer to by map_hash.
type StoragePostgresReadingsConfig struct {
	HostEnv     string `yaml:"host_env"`
	PortEnv     string `yaml:"port_env"`
	UserEnv     string `yaml:"user_env"`
	PasswordEnv string `yaml:"password_env"`
	DatabaseEnv string `yaml:"database_env"`
	Schema      string `yaml:"schema"`     // default bronze
	Table       string `yaml:"table"`      // default readings
	MapsTable   string `yaml:"maps_table"` // default maps
	SSLMode     string `yaml:"sslmode"`    // default disable
}

type StorageTimescaledbConfig struct {
	HostEnv     string `yaml:"host_env"`
	PortEnv     string `yaml:"port_env"`
	UserEnv     string `yaml:"user_env"`
	PasswordEnv string `yaml:"password_env"`
	DatabaseEnv string `yaml:"database_env"`
	Schema      string `yaml:"schema"`
	Table       string `yaml:"table"`
	SSLMode     string `yaml:"sslmode"`
}

func Load(path string) (Config, error) {
	var cfg Config

	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}

	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config: %w", err)
	}

	applyDefaults(&cfg)

	if err := validate(cfg); err != nil {
		return cfg, err
	}

	return cfg, nil
}

func applyDefaults(cfg *Config) {
	for i := range cfg.Inputs {
		input := &cfg.Inputs[i]
		if input.Request.Method == "" {
			input.Request.Method = "GET"
		}
		if input.Request.Timeout == 0 {
			input.Request.Timeout = 5 * time.Second
		}
		if strings.TrimSpace(input.Response.Format) == "" {
			input.Response.Format = "json"
		}
		if r := input.Response.Record; r != nil {
			if r.TSLayout == "" {
				r.TSLayout = time.RFC3339
			}
			if r.TSTimezone == "" {
				r.TSTimezone = "UTC"
			}
		}
		if p := input.Request.Periods; p != nil {
			if p.Placeholder == "" {
				p.Placeholder = "__PERIOD__"
			}
			if p.Timezone == "" {
				p.Timezone = "UTC"
			}
		}
		if input.State != nil {
			if input.State.Placeholder == "" {
				input.State.Placeholder = "__CURSOR__"
			}
			if input.State.InitialValue == "" && input.Response.Record == nil {
				input.State.InitialValue = "0"
			}
		}
		for j := range input.Metrics {
			if input.Metrics[j].Transform.Scale == 0 {
				input.Metrics[j].Transform.Scale = 1
			}
		}
	}
	for i := range cfg.Storage.Outputs {
		if cfg.Storage.Outputs[i].Type != "postgres_readings" {
			continue
		}
		pr := &cfg.Storage.Outputs[i].PostgresReadings
		if pr.Schema == "" {
			pr.Schema = "bronze"
		}
		if pr.Table == "" {
			pr.Table = "readings"
		}
		if pr.MapsTable == "" {
			pr.MapsTable = "maps"
		}
		if pr.SSLMode == "" {
			pr.SSLMode = "disable"
		}
	}
}

var sourcePattern = regexp.MustCompile(`^[a-z0-9_]+$`)

func validate(cfg Config) error {
	if len(cfg.Inputs) == 0 {
		return fmt.Errorf("config must define at least one input")
	}

	for _, input := range cfg.Inputs {
		if input.Name == "" {
			return fmt.Errorf("input name is required")
		}
		if input.Request.URL == "" {
			return fmt.Errorf("input %q is missing request.url", input.Name)
		}
		if input.State != nil {
			if input.State.File == "" {
				return fmt.Errorf("input %q state is missing file", input.Name)
			}
			if input.State.CursorPath == "" && input.Response.Record == nil {
				return fmt.Errorf("input %q state is missing cursor_path", input.Name)
			}
		}
		switch input.Response.Format {
		case "", "json", "xml":
		default:
			return fmt.Errorf("input %q has unsupported response.format %q", input.Name, input.Response.Format)
		}
		if err := validateRecord(input); err != nil {
			return fmt.Errorf("input %q %w", input.Name, err)
		}
		if len(input.Metrics) == 0 {
			return fmt.Errorf("input %q must define at least one metric", input.Name)
		}
		for _, metric := range input.Metrics {
			if metric.Name == "" {
				return fmt.Errorf("input %q has a metric without name", input.Name)
			}
			if metric.ValuePath == "" {
				return fmt.Errorf("input %q metric %q is missing value_path", input.Name, metric.Name)
			}
		}
	}

	readingsOutput := false
	for _, output := range cfg.Storage.Outputs {
		if output.Name == "" {
			return fmt.Errorf("storage output name is required")
		}
		if output.Type == "" {
			return fmt.Errorf("storage output %q must define type", output.Name)
		}
		switch output.Type {
		case "timescaledb":
			if err := validateTimescaledb(output); err != nil {
				return err
			}
		case "postgres_readings":
			if err := validatePostgresReadings(output); err != nil {
				return err
			}
			if output.IsEnabled() {
				readingsOutput = true
			}
		default:
			return fmt.Errorf("storage output %q has unsupported type %q", output.Name, output.Type)
		}
	}
	if readingsOutput {
		if err := validateReadings(cfg); err != nil {
			return err
		}
	}

	return nil
}

// validateRecord checks response.record and the options that depend on it.
func validateRecord(input Input) error {
	record, periods, state := input.Response.Record, input.Request.Periods, input.State
	if record == nil {
		switch {
		case periods != nil:
			return fmt.Errorf("request.periods needs response.record")
		case len(input.Response.EmptyStatus) > 0:
			return fmt.Errorf("response.empty_status needs response.record")
		case state != nil && state.Overlap != 0:
			return fmt.Errorf("state.overlap needs response.record")
		}
		return nil
	}

	if input.Response.Format != "json" {
		return fmt.Errorf("response.record needs response.format json")
	}
	if input.Response.ItemsPath == "" {
		return fmt.Errorf("response.record needs response.items_path")
	}
	if record.TSPath == "" {
		return fmt.Errorf("response.record is missing ts_path")
	}
	if _, err := record.Location(); err != nil {
		return fmt.Errorf("response.record.ts_timezone: %w", err)
	}
	if periods != nil {
		if periods.Unit != "day" && periods.Unit != "month" {
			return fmt.Errorf("request.periods.unit must be day or month, got %q", periods.Unit)
		}
		if periods.Layout == "" {
			return fmt.Errorf("request.periods is missing layout")
		}
		if _, err := periods.Location(); err != nil {
			return fmt.Errorf("request.periods.timezone: %w", err)
		}
		if !strings.Contains(input.Request.URL, periods.Placeholder) && !strings.Contains(input.Request.Body, periods.Placeholder) {
			return fmt.Errorf("request.periods placeholder %q is not in request.url or request.body", periods.Placeholder)
		}
	}
	if state != nil {
		if state.CursorPath != "" {
			return fmt.Errorf("state.cursor_path cannot be used with response.record: the cursor is the record timestamp")
		}
		if _, err := time.Parse(time.RFC3339, state.InitialValue); err != nil {
			return fmt.Errorf("state.initial_value must be an RFC 3339 time with response.record: %w", err)
		}
		if state.Overlap < 0 {
			return fmt.Errorf("state.overlap cannot be negative")
		}
	}
	return nil
}

func validateTimescaledb(output StorageOutput) error {
	if output.Timescaledb.HostEnv == "" {
		return fmt.Errorf("storage output %q timescaledb requires host_env", output.Name)
	}
	if output.Timescaledb.PortEnv == "" {
		return fmt.Errorf("storage output %q timescaledb requires port_env", output.Name)
	}
	if output.Timescaledb.UserEnv == "" {
		return fmt.Errorf("storage output %q timescaledb requires user_env", output.Name)
	}
	if output.Timescaledb.PasswordEnv == "" {
		return fmt.Errorf("storage output %q timescaledb requires password_env", output.Name)
	}
	if output.Timescaledb.DatabaseEnv == "" {
		return fmt.Errorf("storage output %q timescaledb requires database_env", output.Name)
	}
	if output.Timescaledb.Schema == "" {
		return fmt.Errorf("storage output %q timescaledb requires schema", output.Name)
	}
	if output.Timescaledb.Table == "" {
		return fmt.Errorf("storage output %q timescaledb requires table", output.Name)
	}
	return nil
}

func validatePostgresReadings(output StorageOutput) error {
	pr := output.PostgresReadings
	required := []struct{ key, value string }{
		{"host_env", pr.HostEnv},
		{"port_env", pr.PortEnv},
		{"user_env", pr.UserEnv},
		{"password_env", pr.PasswordEnv},
		{"database_env", pr.DatabaseEnv},
	}
	for _, r := range required {
		if r.value == "" {
			return fmt.Errorf("storage output %q postgres_readings requires %s", output.Name, r.key)
		}
	}
	return nil
}

// validateReadings checks what an enabled postgres_readings output needs: the
// row identity, and metric names that are unique within each input, since
// they become the keys of payload.fields.
func validateReadings(cfg Config) error {
	if !sourcePattern.MatchString(cfg.Readings.Source) {
		return fmt.Errorf("a postgres_readings output requires readings.source of lowercase letters, digits and underscores, got %q", cfg.Readings.Source)
	}
	if strings.TrimSpace(cfg.Readings.Plant) == "" {
		return fmt.Errorf("a postgres_readings output requires readings.plant")
	}
	for _, input := range cfg.Inputs {
		seen := make(map[string]bool, len(input.Metrics))
		for _, metric := range input.Metrics {
			if seen[metric.Name] {
				return fmt.Errorf("input %q has metric %q twice; a postgres_readings output needs unique metric names per input", input.Name, metric.Name)
			}
			seen[metric.Name] = true
		}
	}
	return nil
}
