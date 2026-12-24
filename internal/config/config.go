package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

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
type State struct {
	File         string `yaml:"file"`
	Placeholder  string `yaml:"placeholder"`
	CursorPath   string `yaml:"cursor_path"`
	InitialValue string `yaml:"initial_value"`
}

type Request struct {
	Method  string            `yaml:"method"`
	URL     string            `yaml:"url"`
	Timeout time.Duration     `yaml:"timeout"`
	Headers map[string]string `yaml:"headers"`
	Body    string            `yaml:"body"`
}

type Response struct {
	Format    string `yaml:"format"`
	ItemsPath string `yaml:"items_path"`
}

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
		if input.State != nil {
			if input.State.Placeholder == "" {
				input.State.Placeholder = "__CURSOR__"
			}
			if input.State.InitialValue == "" {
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
			if input.State.CursorPath == "" {
				return fmt.Errorf("input %q state is missing cursor_path", input.Name)
			}
		}
		switch input.Response.Format {
		case "", "json", "xml":
		default:
			return fmt.Errorf("input %q has unsupported response.format %q", input.Name, input.Response.Format)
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
