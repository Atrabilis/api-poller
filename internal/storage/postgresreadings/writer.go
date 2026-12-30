// Package postgresreadings is the postgres_readings storage output. It writes
// the samples of a run to a table with the readings layout
// (sql/readings/readings.sql): one row per input and poll, or per input and
// record with response.record, with every metric of the input in
// payload.fields. The metric definitions of each input (the
// "map" that turns a response into named values) go once to a maps table,
// and each row refers to its map by map_hash.
package postgresreadings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Atrabilis/api-poller/internal/config"
	"github.com/Atrabilis/api-poller/internal/poller"
	"github.com/Atrabilis/api-poller/internal/readings"
	"github.com/jackc/pgx/v5"
	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"
)

const (
	backendType = "postgres_readings"
	// protocol is the protocol column of every row this collector writes.
	protocol = "http"
	// MapHashPrefix versions the way a map hash is computed. Change it if the
	// hashed content ever changes, so old and new hashes cannot be confused.
	MapHashPrefix = "m1:"

	connectTimeout = 15 * time.Second
	writeTimeout   = 60 * time.Second
)

// Settings is what the output needs besides its table: the identity of the
// rows and the inputs whose maps it stores.
type Settings struct {
	Source           string
	Plant            string
	Raw              bool
	CollectorVersion string
	Inputs           []config.Input
}

// inputMap is the map of one input and the canonical JSON it was hashed from.
type inputMap struct {
	hash    string
	content []byte
}

type Writer struct {
	name      string
	available bool
	pingErr   error

	db         *sql.DB
	table      *readings.Table
	mapsSQL    string // insert into the maps table; empty when maps are not stored
	settings   Settings
	maps       map[string]inputMap // by input name
	storedMaps map[string]bool     // hashes already sent to the maps table
}

// NewWriter connects to the database and checks the target table against the
// readings contract. A table that cannot take the rows is an error. An
// unreachable server is not: the writer is returned unavailable and every
// write to it fails, so the run is marked as failed and cursors do not
// advance.
func NewWriter(name string, cfg config.StoragePostgresReadingsConfig, settings Settings) (*Writer, error) {
	maps := make(map[string]inputMap, len(settings.Inputs))
	for _, input := range settings.Inputs {
		hash, content, err := InputMap(input)
		if err != nil {
			return nil, fmt.Errorf("storage output %q (type=%s): map of input %q: %w", name, backendType, input.Name, err)
		}
		maps[input.Name] = inputMap{hash: hash, content: content}
	}

	env := map[string]string{}
	for _, key := range []string{cfg.HostEnv, cfg.PortEnv, cfg.UserEnv, cfg.PasswordEnv, cfg.DatabaseEnv} {
		v := os.Getenv(key)
		if key != cfg.PasswordEnv {
			v = strings.TrimSpace(v)
		}
		if v == "" {
			return nil, fmt.Errorf("storage output %q (type=%s): env %s is empty", name, backendType, key)
		}
		env[key] = v
	}
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		url.QueryEscape(env[cfg.UserEnv]),
		url.QueryEscape(env[cfg.PasswordEnv]),
		env[cfg.HostEnv],
		env[cfg.PortEnv],
		url.QueryEscape(env[cfg.DatabaseEnv]),
		url.QueryEscape(cfg.SSLMode),
	)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("storage output %q (type=%s): %w", name, backendType, err)
	}

	w := &Writer{name: name, db: db, settings: settings, maps: maps, storedMaps: map[string]bool{}}

	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		fmt.Printf("WARNING: storage output %q (type=%s) is not reachable: %v\n", name, backendType, err)
		w.pingErr = err
		return w, nil
	}

	table, err := readings.Prepare(ctx, db, cfg.Schema, cfg.Table)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage output %q (type=%s): %w", name, backendType, err)
	}
	if len(table.Skipped) > 0 {
		fmt.Printf("WARNING: storage output %q (type=%s): table %s has no column %s; not written\n",
			name, backendType, table.Target(), strings.Join(table.Skipped, ", "))
	}
	w.table = table

	ok, err := hasMapsTable(ctx, db, cfg.Schema, cfg.MapsTable)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("storage output %q (type=%s): reading the layout of the maps table: %w", name, backendType, err)
	}
	if ok {
		// The table name is a quoted identifier; the values are parameters.
		w.mapsSQL = "INSERT INTO " + pgx.Identifier{cfg.Schema, cfg.MapsTable}.Sanitize() +
			" (map_hash, source, content) VALUES ($1, $2, $3::jsonb) ON CONFLICT (map_hash) DO NOTHING"
	} else {
		fmt.Printf("WARNING: storage output %q (type=%s): maps table %s.%s not found or incomplete; maps are not stored\n",
			name, backendType, cfg.Schema, cfg.MapsTable)
	}

	w.available = true
	fmt.Printf("Storage output %q (type=%s) is reachable; writing to %s\n", name, backendType, table.Target())
	return w, nil
}

// hasMapsTable reports whether schema.table exists with the columns the maps
// are written to.
func hasMapsTable(ctx context.Context, db *sql.DB, schema, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
		SELECT count(*)
		  FROM pg_attribute a
		  JOIN pg_class c ON c.oid = a.attrelid
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relname = $2 AND c.relkind IN ('r', 'p')
		   AND a.attname IN ('map_hash', 'source', 'content') AND NOT a.attisdropped`, schema, table).Scan(&n)
	return n == 3, err
}

func (w *Writer) Name() string {
	if w == nil {
		return ""
	}
	return w.name
}

func (w *Writer) Available() bool {
	return w != nil && w.available
}

// WriteSamples writes the samples of a run as readings, in one transaction.
// The maps of the inputs written are stored first; a map that cannot be
// stored is reported and does not stop the readings.
func (w *Writer) WriteSamples(ctx context.Context, samples []poller.Sample) error {
	if w == nil {
		return nil
	}
	if !w.available {
		return fmt.Errorf("output was not reachable when the run started: %v", w.pingErr)
	}
	rows, err := BuildReadings(samples, w.settings, w.maps)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()

	w.storeMaps(ctx, rows)

	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	changed, err := w.table.Upsert(ctx, tx, rows, 0)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	fmt.Printf("Storage output %q (type=%s): %d readings written (%d new or changed)\n", w.name, backendType, len(rows), changed)
	return nil
}

func (w *Writer) storeMaps(ctx context.Context, rows []readings.Reading) {
	if w.mapsSQL == "" {
		return
	}
	for _, r := range rows {
		m, ok := w.maps[r.Device]
		if !ok || w.storedMaps[m.hash] {
			continue
		}
		if _, err := w.db.ExecContext(ctx, w.mapsSQL, m.hash, w.settings.Source, string(m.content)); err != nil {
			fmt.Printf("WARNING: storage output %q (type=%s): storing map %s: %v\n", w.name, backendType, m.hash, err)
			continue
		}
		w.storedMaps[m.hash] = true
	}
}

func (w *Writer) Close() {
	if w != nil && w.db != nil {
		_ = w.db.Close()
	}
}

// BuildReadings groups samples into readings, one per input and timestamp
// (the poll time, or the record's with response.record), in the order the inputs were polled:
//   - device: the input name; subdevice and record_key: empty strings;
//   - payload.fields: each metric under its name; payload.meta.url: the URL
//     requested, with ${VAR} references instead of their values;
//   - raw: the response body (or the record), when settings.Raw is set;
//   - map_hash: the hash of the input's map (see InputMap).
func BuildReadings(samples []poller.Sample, settings Settings, maps map[string]inputMap) ([]readings.Reading, error) {
	index := map[string]int{}
	var out []readings.Reading
	for _, s := range samples {
		value, err := sampleValue(s)
		if err != nil {
			return nil, fmt.Errorf("input %q metric %q: %w", s.InputName, s.MetricName, err)
		}
		key := s.InputName + "\x00" + s.TS.UTC().Format(time.RFC3339Nano)
		i, ok := index[key]
		if !ok {
			r := readings.Reading{
				Source:           settings.Source,
				Plant:            settings.Plant,
				Device:           s.InputName,
				Timestamp:        s.TS,
				Protocol:         protocol,
				Fields:           map[string]any{},
				Meta:             map[string]any{"url": s.SourceURL},
				CollectorVersion: settings.CollectorVersion,
				MapHash:          maps[s.InputName].hash,
			}
			if settings.Raw && len(s.Response) > 0 {
				r.Raw = s.Response
			}
			i = len(out)
			index[key] = i
			out = append(out, r)
		}
		out[i].Fields[s.MetricName] = value
	}
	return out, nil
}

// sampleValue returns the value a sample carries, as it goes into
// payload.fields.
func sampleValue(s poller.Sample) (any, error) {
	switch s.ValueType {
	case "double":
		if s.ValueDouble != nil {
			return *s.ValueDouble, nil
		}
	case "text":
		if s.ValueText != nil {
			return *s.ValueText, nil
		}
	case "bool":
		if s.ValueBool != nil {
			return *s.ValueBool, nil
		}
	case "json":
		if len(s.ValueJSON) > 0 {
			return s.ValueJSON, nil
		}
		return nil, nil
	}
	return nil, errors.New("sample without a value of its value_type " + s.ValueType)
}

// mapDefinition is what a map hash covers for one input: everything that
// decides how a response becomes named values. The request (URL, method,
// headers, body, timeout) and the cursor are left out: they say where and how
// to ask, may hold secrets, and moving a device to another address does not
// change how its values are read.
type mapDefinition struct {
	Format    string      `json:"format"`
	ItemsPath string      `json:"items_path,omitempty"`
	Record    *mapRecord  `json:"record,omitempty"`
	Metrics   []mapMetric `json:"metrics"`
}

// mapRecord is only present with response.record, so the hash of a map
// without it does not change.
type mapRecord struct {
	TSPath     string `json:"ts_path"`
	TSLayout   string `json:"ts_layout"`
	TSTimezone string `json:"ts_timezone"`
}

type mapMetric struct {
	Name      string            `json:"name"`
	ValuePath string            `json:"value_path"`
	Where     []mapCondition    `json:"where,omitempty"`
	Scale     float64           `json:"scale"`
	Offset    float64           `json:"offset"`
	Labels    map[string]string `json:"labels,omitempty"`
}

type mapCondition struct {
	Path   string `json:"path"`
	Equals any    `json:"equals"`
}

// InputMap returns the hash of the map of input and the canonical JSON it was
// computed from: MapHashPrefix and the hex of the first 16 bytes of its
// sha256, as the readings contract's other collectors do. The JSON is what the
// maps table stores, so a stored hash can be recomputed from its content.
// Defaults are applied before (config.Load does), so a metric written without
// scale and one with scale: 1 share a map.
func InputMap(input config.Input) (hash string, content []byte, err error) {
	def := mapDefinition{
		Format:    input.Response.Format,
		ItemsPath: input.Response.ItemsPath,
		Metrics:   make([]mapMetric, 0, len(input.Metrics)),
	}
	if r := input.Response.Record; r != nil {
		def.Record = &mapRecord{TSPath: r.TSPath, TSLayout: r.TSLayout, TSTimezone: r.TSTimezone}
	}
	for _, m := range input.Metrics {
		mm := mapMetric{
			Name:      m.Name,
			ValuePath: m.ValuePath,
			Scale:     m.Transform.Scale,
			Offset:    m.Transform.Offset,
			Labels:    m.Labels,
		}
		for _, c := range m.Where {
			mm.Where = append(mm.Where, mapCondition{Path: c.Path, Equals: c.Equals})
		}
		def.Metrics = append(def.Metrics, mm)
	}
	// Struct fields marshal in declaration order and map keys sorted, so the
	// output is stable for the same map.
	content, err = json.Marshal(def)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(content)
	return MapHashPrefix + hex.EncodeToString(sum[:16]), content, nil
}
