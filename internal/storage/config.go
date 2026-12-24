package storage

import (
	"fmt"
	"os"

	"github.com/Atrabilis/api-poller/internal/config"
	"github.com/Atrabilis/api-poller/internal/storage/postgresreadings"
	"gopkg.in/yaml.v3"
)

type FileConfig struct {
	Storage Config `yaml:"storage"`
}

type Config struct {
	Outputs []OutputConfig `yaml:"outputs"`
	// Readings is what postgres_readings outputs need besides their table.
	Readings postgresreadings.Settings `yaml:"-"`
}

type OutputConfig struct {
	Name        string            `yaml:"name"`
	Type        string            `yaml:"type"`
	Enabled     *bool             `yaml:"enabled,omitempty"`
	Timescaledb TimescaledbConfig `yaml:"timescaledb,omitempty"`

	PostgresReadings config.StoragePostgresReadingsConfig `yaml:"postgres_readings,omitempty"`
}

type TimescaledbConfig struct {
	HostEnv     string `yaml:"host_env"`
	PortEnv     string `yaml:"port_env"`
	UserEnv     string `yaml:"user_env"`
	PasswordEnv string `yaml:"password_env"`
	DatabaseEnv string `yaml:"database_env"`
	Schema      string `yaml:"schema"`
	Table       string `yaml:"table"`
	SSLMode     string `yaml:"sslmode"`
}

func (o OutputConfig) IsEnabled() bool {
	return o.Enabled == nil || *o.Enabled
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var wrapper FileConfig
	if err := yaml.Unmarshal(data, &wrapper); err != nil {
		return nil, err
	}
	if len(wrapper.Storage.Outputs) == 0 {
		return nil, fmt.Errorf("storage.outputs is empty")
	}
	for i, output := range wrapper.Storage.Outputs {
		if output.Name == "" {
			return nil, fmt.Errorf("storage.outputs[%d].name is empty", i)
		}
		if output.Type == "" {
			return nil, fmt.Errorf("storage.outputs[%d].type is empty", i)
		}
	}

	return &wrapper.Storage, nil
}
