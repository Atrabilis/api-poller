package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/Atrabilis/api-poller/internal/poller"
	"github.com/Atrabilis/api-poller/internal/storage/postgresreadings"
	"github.com/Atrabilis/api-poller/internal/storage/timescale"
)

type Writer interface {
	Name() string
	Available() bool
	WriteSamples(ctx context.Context, samples []poller.Sample) error
	Close()
}

// BuildWriters builds the enabled outputs. An output that cannot be built is
// reported in the returned error and left out, so the others still get the
// samples; the caller must treat the run as failed.
func BuildWriters(cfg Config) ([]Writer, error) {
	var writers []Writer
	var failures []error
	for _, output := range cfg.Outputs {
		if !output.IsEnabled() {
			continue
		}

		var writer Writer
		var err error
		switch output.Type {
		case "timescaledb":
			writer, err = timescale.NewWriter(output.Name, timescale.Config(output.Timescaledb))
		case "postgres_readings":
			writer, err = postgresreadings.NewWriter(output.Name, output.PostgresReadings, cfg.Readings)
		default:
			err = fmt.Errorf("unsupported storage output type %q", output.Type)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("output %q: %w", output.Name, err))
			continue
		}
		writers = append(writers, writer)
	}
	return writers, errors.Join(failures...)
}

// WriteAll writes samples to every writer. A writer that fails does not stop
// the others; the error names each one that failed.
func WriteAll(ctx context.Context, writers []Writer, samples []poller.Sample) error {
	var failures []error
	for _, writer := range writers {
		if err := writer.WriteSamples(ctx, samples); err != nil {
			failures = append(failures, fmt.Errorf("writer %q: %w", writer.Name(), err))
		}
	}
	return errors.Join(failures...)
}

func CloseAll(writers []Writer) {
	for _, writer := range writers {
		writer.Close()
	}
}
