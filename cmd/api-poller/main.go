package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Atrabilis/api-poller/internal/config"
	"github.com/Atrabilis/api-poller/internal/cursor"
	"github.com/Atrabilis/api-poller/internal/poller"
	"github.com/Atrabilis/api-poller/internal/storage"
	"github.com/Atrabilis/api-poller/internal/storage/postgresreadings"
)

func main() {
	var (
		configPath  = flag.String("config", "", "Path to YAML config")
		inputName   = flag.String("input", "", "Optional single input to run")
		prettyPrint = flag.Bool("pretty", false, "Pretty-print output JSON")
		writeOnly   = flag.Bool("write-only", false, "Write to storage without printing samples")
		showVersion = flag.Bool("version", false, "Print the version and exit")
	)
	flag.Parse()

	if *showVersion {
		printVersion()
		return
	}

	if *configPath == "" {
		fmt.Fprintln(os.Stderr, "-config is required")
		os.Exit(2)
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}

	// pollErr names the inputs that failed; the others are still written below.
	samples, cursorUpdates, pollErr := poller.Run(context.Background(), cfg, *inputName)
	if pollErr != nil && len(samples) == 0 {
		reportPollFailures(pollErr)
		os.Exit(1)
	}

	// An output that cannot be built or written does not stop the others; the
	// run then fails without advancing cursors, so the next poll retries.
	writers, initErr := storage.BuildWriters(storage.Config{
		Outputs: toStorageOutputs(cfg.Storage.Outputs),
		Readings: postgresreadings.Settings{
			Source:           cfg.Readings.Source,
			Plant:            cfg.Readings.Plant,
			Raw:              cfg.Readings.Raw,
			CollectorVersion: agentVersion(),
			Inputs:           cfg.Inputs,
		},
	})
	defer storage.CloseAll(writers)
	if initErr != nil {
		reportLines("init storage", initErr)
	}
	writeErr := storage.WriteAll(context.Background(), writers, samples)
	if writeErr != nil {
		reportLines("write storage", writeErr)
	}
	if initErr != nil || writeErr != nil {
		if pollErr != nil {
			reportPollFailures(pollErr)
		}
		storage.CloseAll(writers)
		os.Exit(1)
	}

	// Cursors only advance once the write above is confirmed, so a failed
	// write is retried on the next poll instead of silently skipped.
	for _, update := range cursorUpdates {
		if err := cursor.Write(update.File, update.Value); err != nil {
			fmt.Fprintf(os.Stderr, "write cursor for input %q: %v\n", update.InputName, err)
			os.Exit(1)
		}
	}

	if !*writeOnly {
		encoder := json.NewEncoder(os.Stdout)
		if *prettyPrint {
			encoder.SetIndent("", "  ")
		}
		for _, sample := range samples {
			if err := encoder.Encode(sample); err != nil {
				fmt.Fprintf(os.Stderr, "encode sample: %v\n", err)
				os.Exit(1)
			}
		}
	}

	// Keep a non-zero exit so systemd still marks the run as failed.
	if pollErr != nil {
		reportPollFailures(pollErr)
		storage.CloseAll(writers)
		os.Exit(1)
	}
}

// reportPollFailures prints one "run poller: input ..." line per failed input.
func reportPollFailures(err error) {
	reportLines("run poller", err)
}

// reportLines prints each line of err (one per joined error) after prefix.
func reportLines(prefix string, err error) {
	for _, line := range strings.Split(err.Error(), "\n") {
		fmt.Fprintf(os.Stderr, "%s: %s\n", prefix, line)
	}
}

func toStorageOutputs(outputs []config.StorageOutput) []storage.OutputConfig {
	result := make([]storage.OutputConfig, 0, len(outputs))
	for _, output := range outputs {
		result = append(result, storage.OutputConfig{
			Name:    output.Name,
			Type:    output.Type,
			Enabled: output.Enabled,
			Timescaledb: storage.TimescaledbConfig{
				HostEnv:     output.Timescaledb.HostEnv,
				PortEnv:     output.Timescaledb.PortEnv,
				UserEnv:     output.Timescaledb.UserEnv,
				PasswordEnv: output.Timescaledb.PasswordEnv,
				DatabaseEnv: output.Timescaledb.DatabaseEnv,
				Schema:      output.Timescaledb.Schema,
				Table:       output.Timescaledb.Table,
				SSLMode:     output.Timescaledb.SSLMode,
			},
			PostgresReadings: output.PostgresReadings,
		})
	}
	return result
}
