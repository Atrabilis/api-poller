package poller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Atrabilis/api-poller/internal/config"
	"github.com/Atrabilis/api-poller/internal/cursor"
	"github.com/Atrabilis/api-poller/internal/decode"
	"github.com/Atrabilis/api-poller/internal/extract"
)

// maxPeriods bounds the requests of one run. A cursor further back than this
// is more likely a mistake than an outage.
const maxPeriods = 24

// timeNow is replaced in tests.
var timeNow = time.Now

// runRecordInput polls an input with response.record: every item becomes the
// samples of one row, at the item's own time.
//
// The API may only serve more than what is needed (a whole month, say), so
// the items older than the cursor minus the overlap are dropped here. The
// overlap picks up records corrected or delivered late; the readings output
// leaves the rows that did not change untouched.
//
// It is all or nothing: if a period fails, nothing of the input is written
// and the cursor stays, so the next run asks for the same again.
func runRecordInput(ctx context.Context, input config.Input) ([]Sample, *CursorUpdate, error) {
	now := timeNow().UTC()
	record := *input.Response.Record
	recordZone, err := record.Location()
	if err != nil {
		return nil, nil, err
	}

	var last, since time.Time // zero without state: every item is kept
	if input.State != nil {
		value, err := cursor.Read(input.State.File, input.State.InitialValue)
		if err != nil {
			return nil, nil, fmt.Errorf("read cursor: %w", err)
		}
		last, err = time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return nil, nil, fmt.Errorf("cursor in %s is not a time: %w", input.State.File, err)
		}
		since = last.Add(-input.State.Overlap)
	}

	periods, err := periodStarts(input.Request.Periods, since, now)
	if err != nil {
		return nil, nil, err
	}

	var samples []Sample
	seen := map[time.Time]bool{}
	newest := last
	answered := false
	for _, period := range periods {
		// sourceURL goes into the rows. It keeps the cursor placeholder, or
		// every run would change the rows that are read again.
		sourceURL := replacePeriod(input.Request, input.Request.URL, period)
		requestURL, requestBody := sourceURL, replacePeriod(input.Request, input.Request.Body, period)
		if input.State != nil {
			from := since.UTC().Format(time.RFC3339)
			requestURL = strings.ReplaceAll(requestURL, input.State.Placeholder, from)
			requestBody = strings.ReplaceAll(requestBody, input.State.Placeholder, from)
		}

		body, empty, err := fetch(ctx, input, requestURL, requestBody)
		if err != nil {
			return nil, nil, periodError(input.Request.Periods, period, err)
		}
		if empty {
			continue
		}
		answered = true

		payload, err := decode.Payload(bytes.NewReader(body), input.Response.Format)
		if err != nil {
			return nil, nil, periodError(input.Request.Periods, period, err)
		}
		items, err := extract.ResolveItems(payload, input.Response.ItemsPath)
		if err != nil {
			return nil, nil, periodError(input.Request.Periods, period, err)
		}
		raw, err := extract.RawItems(body, input.Response.ItemsPath)
		if err != nil {
			return nil, nil, periodError(input.Request.Periods, period, err)
		}

		for i, item := range items {
			ts, err := recordTime(item, record, recordZone)
			if err != nil {
				return nil, nil, periodError(input.Request.Periods, period, fmt.Errorf("record %d: %w", i, err))
			}
			if ts.Before(since) {
				continue
			}
			if seen[ts] {
				return nil, nil, periodError(input.Request.Periods, period, fmt.Errorf("two records at %s: one would replace the other", ts.Format(time.RFC3339)))
			}
			seen[ts] = true

			recordSamples, err := samplesOf(item, input, sourceURL, ts)
			if err != nil {
				return nil, nil, periodError(input.Request.Periods, period, fmt.Errorf("record at %s: %w", ts.Format(time.RFC3339), err))
			}
			for j := range recordSamples {
				recordSamples[j].Response = raw[i]
			}
			samples = append(samples, recordSamples...)
			// A record dated in the future must not move the cursor past the
			// ones still to come.
			if ts.After(newest) && !ts.After(now) {
				newest = ts
			}
		}
	}
	if !answered {
		return nil, nil, errors.New("the API reported no records for any period requested")
	}

	var update *CursorUpdate
	if input.State != nil && newest.After(last) {
		update = &CursorUpdate{InputName: input.Name, File: input.State.File, Value: newest.Format(time.RFC3339Nano)}
	}
	return samples, update, nil
}

// samplesOf extracts the metrics of one record. A metric whose where does not
// match is left out.
func samplesOf(item any, input config.Input, sourceURL string, ts time.Time) ([]Sample, error) {
	samples := make([]Sample, 0, len(input.Metrics))
	for _, metric := range input.Metrics {
		match, err := extract.MatchesAll(item, toConditions(metric.Where))
		if err != nil {
			return nil, fmt.Errorf("metric %q filter: %w", metric.Name, err)
		}
		if !match {
			continue
		}
		value, err := extract.Resolve(item, metric.ValuePath)
		if err != nil {
			return nil, fmt.Errorf("metric %q value_path: %w", metric.Name, err)
		}
		sample, err := buildSample(input.Name, metric.Name, sourceURL, ts, metric.Labels, value, metric.Transform)
		if err != nil {
			return nil, fmt.Errorf("metric %q build sample: %w", metric.Name, err)
		}
		samples = append(samples, sample)
	}
	return samples, nil
}

func recordTime(item any, record config.Record, zone *time.Location) (time.Time, error) {
	value, err := extract.Resolve(item, record.TSPath)
	if err != nil {
		return time.Time{}, fmt.Errorf("ts_path: %w", err)
	}
	text, ok := value.(string)
	if !ok {
		return time.Time{}, fmt.Errorf("ts_path %q is not a string", record.TSPath)
	}
	ts, err := time.ParseInLocation(record.TSLayout, text, zone)
	if err != nil {
		return time.Time{}, fmt.Errorf("ts_path: %w", err)
	}
	return ts.UTC(), nil
}

// periodStarts lists the first day of every period from the one holding since
// to the one holding now, oldest first. A zero since asks only for the
// current one. Without periods it returns a single zero time: one request.
//
// The dates are those of the configured zone, but are returned at 00:00 UTC:
// some zones change their clocks at midnight, so a day may have no 00:00.
func periodStarts(p *config.Periods, since, now time.Time) ([]time.Time, error) {
	if p == nil {
		return []time.Time{{}}, nil
	}
	zone, err := p.Location()
	if err != nil {
		return nil, err
	}
	if since.IsZero() || since.After(now) {
		since = now
	}
	months, days := 0, 1
	if p.Unit == "month" {
		months, days = 1, 0
	}
	start := func(t time.Time) time.Time {
		y, m, d := t.In(zone).Date()
		if p.Unit == "month" {
			d = 1
		}
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	var starts []time.Time
	for t, end := start(since), start(now); !t.After(end); t = t.AddDate(0, months, days) {
		if len(starts) == maxPeriods {
			return nil, fmt.Errorf("more than %d periods since %s: set a later cursor or initial_value", maxPeriods, since.Format(time.RFC3339))
		}
		starts = append(starts, t)
	}
	return starts, nil
}

func replacePeriod(req config.Request, text string, period time.Time) string {
	if req.Periods == nil {
		return text
	}
	return strings.ReplaceAll(text, req.Periods.Placeholder, period.Format(req.Periods.Layout))
}

func periodError(p *config.Periods, period time.Time, err error) error {
	if p == nil {
		return err
	}
	return fmt.Errorf("period %s: %w", period.Format(p.Layout), err)
}
