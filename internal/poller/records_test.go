package poller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Atrabilis/api-poller/internal/config"
	"github.com/Atrabilis/api-poller/internal/cursor"
)

const testKey = "s3cret/key+1"

// monthlyAPI serves 15-minute records by whole month, needs the key in the URL
// and answers 404 for a month without records, naming the URL asked.
func monthlyAPI(t *testing.T, months map[string][]string) (*httptest.Server, *[]string) {
	t.Helper()
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("key") == "" {
			http.Error(w, "no key", http.StatusForbidden)
			return
		}
		asked = append(asked, q.Get("period"))
		records, ok := months[q.Get("period")]
		if !ok {
			http.Error(w, "no records found", http.StatusNotFound)
			return
		}
		var items []string
		for i, ts := range records {
			items = append(items, fmt.Sprintf(`{"utc":%q,"in":0,"out": %d.50}`, ts, i))
		}
		_, _ = fmt.Fprintf(w, `[{"point":"P1","values":[%s]}]`, strings.Join(items, ","))
	}))
	t.Cleanup(server.Close)
	return server, &asked
}

func recordInput(t *testing.T, url string) config.Input {
	t.Helper()
	t.Setenv("TEST_API_KEY", testKey)
	return config.Input{
		Name: "meter_1",
		Request: config.Request{
			Method:  "GET",
			URL:     url + "/m?period=__PERIOD__&key=${TEST_API_KEY}",
			Timeout: 5 * time.Second,
			Periods: &config.Periods{Placeholder: "__PERIOD__", Unit: "month", Layout: "200601", Timezone: "America/Santiago"},
		},
		Response: config.Response{
			Format: "json", ItemsPath: "$[0].values", EmptyStatus: []int{404},
			Record: &config.Record{TSPath: "$.utc", TSLayout: "2006-01-02T15:04:05", TSTimezone: "UTC"},
		},
		Metrics: []config.Metric{
			{Name: "in", ValuePath: "$.in", Transform: config.Transform{Scale: 1}},
			{Name: "out", ValuePath: "$.out", Transform: config.Transform{Scale: 1}},
		},
		State: &config.State{
			File: filepath.Join(t.TempDir(), "cursor.json"), Placeholder: "__CURSOR__",
			InitialValue: "2026-01-01T02:30:00Z", Overlap: 15 * time.Minute,
		},
	}
}

func at(t *testing.T, value string) {
	t.Helper()
	now, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	timeNow = func() time.Time { return now }
	t.Cleanup(func() { timeNow = time.Now })
}

func stamps(samples []Sample, metric string) []string {
	var out []string
	for _, s := range samples {
		if s.MetricName == metric {
			out = append(out, s.TS.Format("2006-01-02T15:04"))
		}
	}
	return out
}

func TestRecordsAcrossAMonthChange(t *testing.T) {
	// Local months: 03:00 UTC is midnight in the zone of the periods.
	months := map[string][]string{
		"202512": {"2026-01-01T02:00:00", "2026-01-01T02:15:00", "2026-01-01T02:30:00", "2026-01-01T02:45:00"},
		"202601": {"2026-01-01T03:00:00", "2026-01-01T03:15:00"},
	}
	server, asked := monthlyAPI(t, months)
	input := recordInput(t, server.URL)
	at(t, "2026-01-01T04:00:00Z")

	samples, updates, err := Run(context.Background(), config.Config{Inputs: []config.Input{input}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"202512", "202601"}; !slices.Equal(*asked, want) {
		t.Errorf("periods asked = %v, want %v", *asked, want)
	}
	want := []string{"2026-01-01T02:15", "2026-01-01T02:30", "2026-01-01T02:45", "2026-01-01T03:00", "2026-01-01T03:15"}
	if got := stamps(samples, "out"); !slices.Equal(got, want) {
		t.Errorf("records = %v, want %v", got, want)
	}
	if len(updates) != 1 || updates[0].Value != "2026-01-01T03:15:00Z" {
		t.Fatalf("cursor updates = %+v", updates)
	}
	first := samples[1]
	if *first.ValueDouble != 1.5 || string(first.Response) != `{"utc":"2026-01-01T02:15:00","in":0,"out": 1.50}` {
		t.Errorf("value = %v, raw = %s", *first.ValueDouble, first.Response)
	}
	if !strings.HasSuffix(first.SourceURL, "/m?period=202512&key=${TEST_API_KEY}") {
		t.Errorf("source url = %q", first.SourceURL)
	}

	// The next run only repeats the overlap, and nothing new keeps the cursor.
	if err := cursor.Write(updates[0].File, updates[0].Value); err != nil {
		t.Fatal(err)
	}
	*asked = nil
	samples, updates, err = Run(context.Background(), config.Config{Inputs: []config.Input{input}}, "meter_1")
	if err != nil || len(updates) != 0 {
		t.Fatalf("second run: updates=%+v err=%v", updates, err)
	}
	if got := stamps(samples, "out"); !slices.Equal(got, want[3:]) || !slices.Equal(*asked, []string{"202601"}) {
		t.Errorf("second run: records = %v, periods = %v", got, *asked)
	}
}

func TestRecordsEmptyPeriods(t *testing.T) {
	// The month just started and has no records yet: the previous one is enough.
	server, _ := monthlyAPI(t, map[string][]string{"202512": {"2026-01-01T02:45:00"}})
	input := recordInput(t, server.URL)
	at(t, "2026-01-01T03:10:00Z")
	samples, _, err := Run(context.Background(), config.Config{Inputs: []config.Input{input}}, "")
	if err != nil || len(samples) != 2 {
		t.Fatalf("samples=%d err=%v", len(samples), err)
	}

	// No period answered: a wrong point would look the same, so it is an error.
	empty, _ := monthlyAPI(t, nil)
	input = recordInput(t, empty.URL)
	if _, _, err := Run(context.Background(), config.Config{Inputs: []config.Input{input}}, ""); err == nil || !strings.Contains(err.Error(), "no records for any period") {
		t.Fatalf("err = %v", err)
	}
}

func TestRecordsFutureTimestampDoesNotMoveTheCursor(t *testing.T) {
	server, _ := monthlyAPI(t, map[string][]string{"202512": {"2026-01-01T02:45:00", "2027-05-01T00:00:00"}})
	input := recordInput(t, server.URL)
	at(t, "2026-01-01T02:59:00Z")
	_, updates, err := Run(context.Background(), config.Config{Inputs: []config.Input{input}}, "")
	if err != nil || len(updates) != 1 || updates[0].Value != "2026-01-01T02:45:00Z" {
		t.Fatalf("updates=%+v err=%v", updates, err)
	}
}

func TestRecordsRejectsTwoRecordsAtTheSameTime(t *testing.T) {
	server, _ := monthlyAPI(t, map[string][]string{"202512": {"2026-01-01T02:45:00", "2026-01-01T02:45:00"}})
	input := recordInput(t, server.URL)
	at(t, "2026-01-01T02:59:00Z")
	samples, updates, err := Run(context.Background(), config.Config{Inputs: []config.Input{input}}, "")
	if err == nil || !strings.Contains(err.Error(), "period 202512: two records at 2026-01-01T02:45:00Z") || len(samples)+len(updates) != 0 {
		t.Fatalf("samples=%d updates=%d err=%v", len(samples), len(updates), err)
	}
}

func TestErrorsDoNotShowURLSecrets(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect followed to another server, Referer %q", r.Referer())
	}))
	defer other.Close()
	servers := map[string]http.HandlerFunc{
		"status":   func(w http.ResponseWriter, r *http.Request) { http.Error(w, "bad request "+r.URL.String(), 400) },
		"redirect": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, http.StatusFound) },
		"closed": func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		},
	}
	for name, handler := range servers {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			_, _, err := Run(context.Background(), config.Config{Inputs: []config.Input{recordInput(t, server.URL)}}, "")
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "${TEST_API_KEY}") && name != "redirect" {
				t.Errorf("error = %v", err)
			}
		})
	}
}

func TestURLReferenceWithoutValue(t *testing.T) {
	_ = os.Unsetenv("TEST_API_UNSET")
	if _, _, err := expandURL("http://h/?k=${TEST_API_UNSET}"); err == nil || !strings.Contains(err.Error(), "TEST_API_UNSET is empty") {
		t.Fatalf("err = %v", err)
	}
	const odata = "http://h/items?$filter=id gt 3&$top=5"
	if got, _, err := expandURL(odata); err != nil || got != odata {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestPeriodStarts(t *testing.T) {
	parse := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	list := func(unit, since, now string) []string {
		p := &config.Periods{Unit: unit, Layout: "20060102", Timezone: "America/Santiago"}
		var from time.Time
		if since != "" {
			from = parse(since)
		}
		starts, err := periodStarts(p, from, parse(now))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, s := range starts {
			out = append(out, s.Format(p.Layout))
		}
		return out
	}
	// 2026-09-06 has no 00:00 in this zone: clocks go from 23:59 to 01:00.
	if got := list("day", "2026-09-05T12:00:00Z", "2026-09-07T12:00:00Z"); !slices.Equal(got, []string{"20260905", "20260906", "20260907"}) {
		t.Errorf("days = %v", got)
	}
	if got := list("month", "2026-01-31T12:00:00Z", "2026-03-01T12:00:00Z"); !slices.Equal(got, []string{"20260101", "20260201", "20260301"}) {
		t.Errorf("months = %v", got)
	}
	if got := list("month", "", "2026-03-01T02:59:00Z"); !slices.Equal(got, []string{"20260201"}) {
		t.Errorf("current month = %v", got)
	}
	p := &config.Periods{Unit: "day", Timezone: "UTC"}
	if _, err := periodStarts(p, parse("2026-01-01T00:00:00Z"), parse("2026-03-01T00:00:00Z")); err == nil {
		t.Error("expected the period limit to be reported")
	}
}
