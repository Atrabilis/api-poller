package main

// End-to-end test of response.record: the real binary, run twice against an
// API that serves whole months, writes one row per record to a readings table.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestE2ERecordsWriteOneRowPerRecord(t *testing.T) {
	e := setupAPIE2E(t)
	schema := e.createReadingsTables(t)
	ctx := context.Background()

	// Hourly records of the last 10 hours; value is the hour's position.
	base := time.Now().UTC().Truncate(time.Hour).Add(-10 * time.Hour)
	var mu sync.Mutex // guards values: the handler runs in the server's goroutines
	values := []float64{0, 1, 2, 3, 4, 5, 6, 7, 8}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("key") != "s3cret" {
			http.Error(w, "forbidden "+r.URL.String(), http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var items []string
		for i, v := range values {
			ts := base.Add(time.Duration(i) * time.Hour)
			if ts.Format("200601") == q.Get("period") {
				items = append(items, fmt.Sprintf(`{"utc":%q,"kwh":%v}`, ts.Format("2006-01-02T15:04:05"), v))
			}
		}
		if len(items) == 0 {
			http.Error(w, "no records found", http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `[{"values":[%s]}]`, strings.Join(items, ","))
	}))
	defer srv.Close()

	state := filepath.Join(t.TempDir(), "state", "meter.json")
	inputs := fmt.Sprintf(`  - name: meter_1
    state: {file: %s, initial_value: %q, overlap: 3h}
    request:
      url: %s/m?period=__PERIOD__&key=${E2E_API_KEY}
      periods: {unit: month, layout: "200601"}
    response:
      items_path: $[0].values
      empty_status: [404]
      record: {ts_path: $.utc, ts_layout: "2006-01-02T15:04:05"}
    metrics:
      - {name: energy, value_path: $.kwh, labels: {unit: kWh}}
`, state, base.Add(5*time.Hour).Format(time.RFC3339), srv.URL)
	configPath := e.readingsConfig(t, "E2E_PG_PORT", "readings", inputs)
	table := schema + ".readings"

	// A wrong key fails without showing it.
	e.env = append(e.env, "E2E_API_KEY=wr0ngkey")
	out, err := e.run(t, configPath)
	if err == nil || strings.Contains(out, "wr0ngkey") || !strings.Contains(out, "${E2E_API_KEY}") {
		t.Fatalf("wrong key: err=%v\n%s", err, out)
	}

	e.env = append(e.env, "E2E_API_KEY=s3cret")
	if out, err := e.run(t, configPath); err != nil {
		t.Fatalf("run 1: %v\n%s", err, out)
	}
	// Records 2 to 8: from the initial value minus the overlap.
	var n int
	var first time.Time
	if err := e.conn.QueryRow(ctx, "SELECT count(*), min(ts) FROM "+table).Scan(&n, &first); err != nil {
		t.Fatal(err)
	}
	if n != 7 || !first.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("run 1: %d rows from %s", n, first)
	}
	if got, err := os.ReadFile(state); err != nil || !strings.Contains(string(got), base.Add(8*time.Hour).Format(time.RFC3339)) {
		t.Fatalf("cursor = %s, %v", got, err)
	}

	// One new record, one corrected inside the overlap and one outside it.
	mu.Lock()
	values[2], values[6] = 20, 60
	values = append(values, 9)
	mu.Unlock()
	out, err = e.run(t, configPath)
	if err != nil {
		t.Fatalf("run 2: %v\n%s", err, out)
	}
	if !strings.Contains(out, "5 readings written (2 new or changed)") {
		t.Errorf("run 2 should write only what is new or corrected\n%s", out)
	}
	var got string
	if err := e.conn.QueryRow(ctx, "SELECT string_agg(payload->'fields'->>'energy', ',' ORDER BY ts) FROM "+table).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "2,3,4,5,60,7,8,9" {
		t.Errorf("values = %s", got)
	}

	// Each row keeps its own record as raw, and the key is nowhere.
	var raw, url string
	if err := e.conn.QueryRow(ctx, "SELECT convert_from(raw,'UTF8'), payload->'meta'->>'url' FROM "+table+" ORDER BY ts DESC LIMIT 1").Scan(&raw, &url); err != nil {
		t.Fatal(err)
	}
	if raw != fmt.Sprintf(`{"utc":%q,"kwh":9}`, base.Add(9*time.Hour).Format("2006-01-02T15:04:05")) || !strings.HasSuffix(url, "key=${E2E_API_KEY}") {
		t.Errorf("raw = %s, url = %s", raw, url)
	}
	for _, q := range []string{
		"SELECT count(*) FROM " + table + " r WHERE r::text LIKE '%s3cret%'",
		"SELECT count(*) FROM " + schema + ".maps m WHERE m::text LIKE '%s3cret%'",
		"SELECT count(*) FROM " + e.table + " s WHERE s::text LIKE '%s3cret%'",
	} {
		if err := e.conn.QueryRow(ctx, q).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: %d rows with the key, %v", q, n, err)
		}
	}
}
