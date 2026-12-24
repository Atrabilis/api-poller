package postgresreadings

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Atrabilis/api-poller/internal/config"
	"github.com/Atrabilis/api-poller/internal/poller"
)

func f64(v float64) *float64 { return &v }
func str(v string) *string   { return &v }
func boolean(v bool) *bool   { return &v }

func TestBuildReadingsGroupsOneRowPerInputAndPoll(t *testing.T) {
	ts1 := time.Date(2026, 12, 24, 12, 0, 0, 123000000, time.UTC)
	ts2 := ts1.Add(40 * time.Millisecond)
	body1 := []byte(`{"io":{"ai":[{"aiIndex":0,"aiValueScaled":5.2}]}}`)
	body2 := []byte(`<response><roll>12.5</roll></response>`)
	samples := []poller.Sample{
		{InputName: "io_a", MetricName: "irr(w.m-2)", ValueType: "double", ValueDouble: f64(780), TS: ts1, SourceURL: "http://10.0.0.1/api/slot/0/io/ai", Response: body1},
		{InputName: "io_a", MetricName: "temp(C)", ValueType: "double", ValueDouble: f64(31.5), TS: ts1, SourceURL: "http://10.0.0.1/api/slot/0/io/ai", Response: body1},
		{InputName: "tracker_1", MetricName: "roll", ValueType: "double", ValueDouble: f64(12.5), TS: ts2, SourceURL: "http://10.0.0.2/status.xml?dev=1", Response: body2},
		{InputName: "tracker_1", MetricName: "action", ValueType: "text", ValueText: str("TRACK"), TS: ts2, SourceURL: "http://10.0.0.2/status.xml?dev=1", Response: body2},
		{InputName: "tracker_1", MetricName: "fault", ValueType: "bool", ValueBool: boolean(false), TS: ts2, SourceURL: "http://10.0.0.2/status.xml?dev=1", Response: body2},
		{InputName: "tracker_1", MetricName: "modes", ValueType: "json", ValueJSON: json.RawMessage(`[1,2]`), TS: ts2, SourceURL: "http://10.0.0.2/status.xml?dev=1", Response: body2},
	}
	maps := map[string]inputMap{"io_a": {hash: "m1:aaa"}, "tracker_1": {hash: "m1:bbb"}}
	settings := Settings{Source: "io_modules", Plant: "site", Raw: true, CollectorVersion: "v0.1.0+abc"}

	got, err := BuildReadings(samples, settings, maps)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d readings, want 2 (one per input)", len(got))
	}
	a, b := got[0], got[1]
	if a.Source != "io_modules" || a.Plant != "site" || a.Device != "io_a" || a.Subdevice != "" || a.RecordKey != "" ||
		!a.Timestamp.Equal(ts1) || a.Protocol != "http" || a.CollectorVersion != "v0.1.0+abc" || a.MapHash != "m1:aaa" {
		t.Errorf("unexpected identity of the first reading: %+v", a)
	}
	if a.Fields["irr(w.m-2)"] != 780.0 || a.Fields["temp(C)"] != 31.5 || len(a.Fields) != 2 {
		t.Errorf("first reading fields = %v", a.Fields)
	}
	if a.Meta["url"] != "http://10.0.0.1/api/slot/0/io/ai" || string(a.Raw) != string(body1) {
		t.Errorf("first reading meta/raw = %v %q", a.Meta, a.Raw)
	}
	if b.Device != "tracker_1" || b.MapHash != "m1:bbb" || !b.Timestamp.Equal(ts2) || string(b.Raw) != string(body2) {
		t.Errorf("unexpected second reading: %+v", b)
	}
	if b.Fields["roll"] != 12.5 || b.Fields["action"] != "TRACK" || b.Fields["fault"] != false || string(b.Fields["modes"].(json.RawMessage)) != `[1,2]` {
		t.Errorf("second reading fields = %v", b.Fields)
	}

	settings.Raw = false
	got, err = BuildReadings(samples, settings, maps)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Raw != nil || got[1].Raw != nil {
		t.Errorf("raw must be empty without readings.raw")
	}
}

func TestBuildReadingsSeparatesPollsOfTheSameInput(t *testing.T) {
	ts := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	samples := []poller.Sample{
		{InputName: "io_a", MetricName: "v", ValueType: "double", ValueDouble: f64(1), TS: ts},
		{InputName: "io_a", MetricName: "v", ValueType: "double", ValueDouble: f64(2), TS: ts.Add(time.Minute)},
	}
	got, err := BuildReadings(samples, Settings{Source: "s", Plant: "p"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Fields["v"] != 1.0 || got[1].Fields["v"] != 2.0 {
		t.Fatalf("got %+v", got)
	}
	if got[0].MapHash != "" {
		t.Errorf("an input without a map gets no map_hash, got %q", got[0].MapHash)
	}
}

func TestBuildReadingsRejectsSampleWithoutValue(t *testing.T) {
	_, err := BuildReadings([]poller.Sample{{InputName: "io_a", MetricName: "v", ValueType: "double"}}, Settings{}, nil)
	if err == nil || !strings.Contains(err.Error(), `metric "v"`) {
		t.Fatalf("expected an error naming the metric, got %v", err)
	}
}

func moxaLikeInput(url string) config.Input {
	return config.Input{
		Name:     "io_a",
		Request:  config.Request{Method: "GET", URL: url, Headers: map[string]string{"Authorization": "${SECRET}"}},
		Response: config.Response{Format: "json", ItemsPath: "$.io.ai"},
		Metrics: []config.Metric{
			{Name: "irr(w.m-2)", ValuePath: "$.aiValueScaled", Where: []config.Condition{{Path: "$.aiIndex", Equals: 0}},
				Transform: config.Transform{Scale: 150, Offset: 0}, Labels: map[string]string{"unit": "w.m-2", "device": "IO1"}},
			{Name: "temp(C)", ValuePath: "$.aiValueScaled", Where: []config.Condition{{Path: "$.aiIndex", Equals: 1}},
				Transform: config.Transform{Scale: 1}},
		},
	}
}

func TestInputMapCoversExtractionNotRequest(t *testing.T) {
	h1, content, err := InputMap(moxaLikeInput("http://10.0.0.1/api/slot/0/io/ai"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h1, MapHashPrefix) || len(h1) != len(MapHashPrefix)+32 {
		t.Fatalf("hash %q does not have the expected form", h1)
	}
	want := `{"format":"json","items_path":"$.io.ai","metrics":[` +
		`{"name":"irr(w.m-2)","value_path":"$.aiValueScaled","where":[{"path":"$.aiIndex","equals":0}],"scale":150,"offset":0,"labels":{"device":"IO1","unit":"w.m-2"}},` +
		`{"name":"temp(C)","value_path":"$.aiValueScaled","where":[{"path":"$.aiIndex","equals":1}],"scale":1,"offset":0}]}`
	if string(content) != want {
		t.Fatalf("content =\n%s\nwant\n%s", content, want)
	}
	if strings.Contains(string(content), "SECRET") || strings.Contains(string(content), "10.0.0.1") {
		t.Fatalf("the map must leave the request out: %s", content)
	}

	// Another address, same extraction: same map.
	h2, _, err := InputMap(moxaLikeInput("http://10.0.0.9/api/slot/0/io/ai"))
	if err != nil {
		t.Fatal(err)
	}
	if h2 != h1 {
		t.Errorf("moving the device changed the map hash: %s vs %s", h1, h2)
	}

	// A different scale is a different map.
	changed := moxaLikeInput("http://10.0.0.1/api/slot/0/io/ai")
	changed.Metrics[0].Transform.Scale = 100
	h3, _, err := InputMap(changed)
	if err != nil {
		t.Fatal(err)
	}
	if h3 == h1 {
		t.Errorf("changing a scale must change the map hash")
	}
}
