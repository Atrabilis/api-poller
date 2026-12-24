package readings

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestNormalizeValue(t *testing.T) {
	ts := time.Date(2026, 12, 23, 10, 0, 0, 0, time.FixedZone("x", -3*3600))
	cases := []struct {
		in   any
		want any
	}{
		{math.NaN(), "NaN"},
		{math.Inf(1), "Infinity"},
		{math.Inf(-1), "-Infinity"},
		{12.0, int64(12)},
		{12.5, 12.5},
		// Only exact whole numbers become integers: a tiny value stays as is.
		{1e-10, 1e-10},
		{ts, "2026-12-23T13:00:00Z"},
		{"NAN", "NAN"},
		{int64(7), int64(7)},
		{true, true},
		{nil, nil},
	}
	for _, c := range cases {
		if got := NormalizeValue(c.in); got != c.want {
			t.Errorf("NormalizeValue(%#v) = %#v, want %#v", c.in, got, c.want)
		}
	}
}

func TestPayloadEncodesFieldsAndMeta(t *testing.T) {
	b, err := Payload(Reading{
		Fields: map[string]any{"GHI_Avg": math.NaN(), "RECORD": 3.0, "curve": json.RawMessage(`[1,2]`)},
		Meta:   map[string]any{"file": "a.dat", "line": 7},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"fields":{"GHI_Avg":"NaN","RECORD":3,"curve":[1,2]},"meta":{"file":"a.dat","line":7}}`
	if string(b) != want {
		t.Fatalf("Payload = %s, want %s", b, want)
	}

	b, err = Payload(Reading{Fields: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"fields":{}}` {
		t.Fatalf("Payload without meta = %s", b)
	}
}

func TestDedupeKeepsLastValuesAtFirstPosition(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := []Reading{
		{Source: "s", Plant: "p", Device: "d", Timestamp: ts, Fields: map[string]any{"v": 1}},
		{Source: "s", Plant: "p", Device: "d", Timestamp: ts.Add(time.Minute), Fields: map[string]any{"v": 2}},
		// Same instant in another zone: the same key.
		{Source: "s", Plant: "p", Device: "d", Timestamp: ts.In(time.FixedZone("x", 3600)), Fields: map[string]any{"v": 3}},
		{Source: "s", Plant: "p", Device: "d", Timestamp: ts, RecordKey: "9", Fields: map[string]any{"v": 4}},
	}
	got := dedupe(rows)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if got[0].Fields["v"] != 3 || got[1].Fields["v"] != 2 || got[2].Fields["v"] != 4 {
		t.Fatalf("dedupe = %+v", got)
	}
}

func TestInsertSQL(t *testing.T) {
	tbl := &Table{
		target:        `"bronze"."readings"`,
		columns:       []string{"source", "plant", "device", "subdevice", "ts", "record_key", "payload", "protocol", "raw", "collector_version"},
		hasIngestedAt: true,
	}
	got := tbl.insertSQL(2)
	for _, want := range []string{
		`INSERT INTO "bronze"."readings" AS t (source, plant, device, subdevice, ts, record_key, payload, protocol, raw, collector_version, ingested_at) VALUES ($1, `,
		`$10, now()), ($11, `,
		`$20, now()) ON CONFLICT (source, plant, device, subdevice, ts, record_key) DO UPDATE SET `,
		`payload = EXCLUDED.payload, protocol = EXCLUDED.protocol, raw = EXCLUDED.raw, collector_version = EXCLUDED.collector_version, ingested_at = now()`,
		// collector_version is written but does not count as a change.
		` WHERE (t.payload, t.protocol, t.raw) IS DISTINCT FROM (EXCLUDED.payload, EXCLUDED.protocol, EXCLUDED.raw)`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("insertSQL lacks %q\ngot: %s", want, got)
		}
	}

	tbl.hasIngestedAt = false
	if got := tbl.insertSQL(1); strings.Contains(got, "ingested_at") || strings.Contains(got, "now()") {
		t.Errorf("insertSQL without ingested_at: %s", got)
	}
}

func TestArgsFollowColumnOrder(t *testing.T) {
	tbl := &Table{columns: []string{"source", "plant", "device", "subdevice", "ts", "record_key", "payload", "protocol", "tags", "raw", "collector_version", "map_hash"}}
	ts := time.Date(2026, 12, 23, 10, 0, 0, 0, time.FixedZone("x", -3*3600))
	args, err := tbl.args(Reading{
		Source: "s", Plant: "p", Device: "d", Timestamp: ts, Protocol: "file",
		Fields: map[string]any{"v": 1.5}, Raw: []byte("line"), CollectorVersion: "v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != len(tbl.columns) {
		t.Fatalf("len(args) = %d, want %d", len(args), len(tbl.columns))
	}
	if args[3] != "" || args[5] != "" {
		t.Errorf("subdevice and record_key must be '' when empty, got %#v %#v", args[3], args[5])
	}
	if got := args[4].(time.Time); got.Location() != time.UTC || !got.Equal(ts) {
		t.Errorf("ts = %v, want %v in UTC", got, ts)
	}
	if args[6] != `{"fields":{"v":1.5}}` {
		t.Errorf("payload = %v", args[6])
	}
	if args[8] != nil || args[11] != nil {
		t.Errorf("empty tags and map_hash must be NULL, got %#v %#v", args[8], args[11])
	}
	if string(args[9].([]byte)) != "line" || args[10] != "v1" {
		t.Errorf("raw/collector_version = %#v %#v", args[9], args[10])
	}
}
