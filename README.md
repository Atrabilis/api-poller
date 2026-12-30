# api-poller

Declarative HTTP API poller for devices that expose telemetry over HTTP APIs.

The first goal is to support devices such as Moxa IO modules and Soltec
trackers without needing a new binary deploy every time a new payload shape
appears. The binary reads YAML, fetches HTTP payloads, extracts metrics using
declarative paths and filters, prints the resulting samples, and can persist
them to PostgreSQL/TimescaleDB.

## Current scope

- HTTP requests (any method) with configurable headers, timeout, and an optional request body
- JSON and XML response parsing into generic Go values
- Declarative extraction using `items_path`, `value_path`, and `where`
- Simple numeric transforms with `scale` and `offset`
- Records that carry their own time (`response.record`), and APIs that only
  serve whole days or months (`request.periods`)
- NDJSON output to validate configs against real devices
- PostgreSQL/TimescaleDB storage with env-driven connection settings
- A readings output (`postgres_readings`): one row per input and poll in a
  generic readings table, with the response body and the metric map kept

## Example

```bash
go run ./cmd/api-poller --config ./examples/psda_moxa_demo.yml --pretty
```

Soltec-style XML polling looks like this:

```yaml
inputs:
  - name: psda_soltec_tracker_1
    request:
      method: GET
      url: http://127.0.0.1:13320/status.xml
      timeout: 5s
      headers:
        Authorization: Basic YWRtaW46c29sdGVj
    response:
      format: xml
    metrics:
      - name: roll
        value_path: $.roll
        labels:
          plant: psda
          device: soltec_atamo_1
      - name: action
        value_path: $.action
        labels:
          plant: psda
          device: soltec_atamo_1
```

If you want to write without printing:

```bash
go run ./cmd/api-poller --config ./examples/psda_moxa_demo.yml --write-only
```

## YAML model

```yaml
storage:
  outputs:
    - name: local_timescale
      type: timescaledb
      enabled: true
      timescaledb:
        host_env: TIMESCALE_HOST_LOCAL
        port_env: TIMESCALE_PORT_LOCAL
        user_env: TIMESCALE_USER_LOCAL
        password_env: TIMESCALE_PASSWORD_LOCAL
        database_env: TIMESCALE_DB_LOCAL
        schema: telemetry
        table: api_samples
        sslmode: disable

inputs:
  - name: psda_ai_demo
    request:
      method: GET
      url: http://127.0.0.1:18091/api/slot/0/io/ai
      timeout: 5s
      headers:
        Accept: vdn.dac.v1
        Content-Type: application/json
    response:
      format: json
      items_path: $.io.ai
    metrics:
      - name: 1RC401_w_m2
        value_path: $.aiValueScaled
        where:
          - path: $.aiIndex
            equals: 0
        transform:
          scale: 150
          offset: 0
        labels:
          unit: w.m-2
          device: 1MX401
```

To poll an endpoint that requires a request body (e.g. a `POST` with a JSON
filter), set `request.method` and `request.body`:

```yaml
inputs:
  - name: kizeo_form_1081184
    request:
      method: POST
      url: https://forms.kizeo.com/rest/v3/forms/1081184/data/advanced
      timeout: 10s
      headers:
        Authorization: "{{ kizeo_api_token }}"
        Content-Type: application/json
      body: |
        {"filters":[],"order":[{"col":"_id","type":"desc"}]}
    response:
      format: json
      items_path: $.data
    metrics:
      - name: tracker_1_atamo_i
        value_path: $.tracker_1_atamo_i
```

`body` is sent verbatim as the request payload; it's optional and only used
when set, so existing `GET`-only inputs are unaffected.

## Incremental polling with a cursor

Some APIs return every record on every call unless you tell them where you
left off (e.g. `_id > last_seen`). An input can opt into that by adding a
`state` block:

```yaml
inputs:
  - name: kizeo_form_1081184
    state:
      file: /var/lib/atamostec/api-poller/kizeo_form_1081184.cursor.json
      placeholder: "__CURSOR__"   # optional, defaults to "__CURSOR__"
      cursor_path: $._id          # path resolved against each extracted item
      initial_value: "0"          # optional, defaults to "0"
    request:
      method: POST
      url: https://forms.kizeo.com/rest/v3/forms/1081184/data/advanced
      timeout: 10s
      headers:
        Authorization: "{{ kizeo_api_token }}"
        Content-Type: application/json
      body: |
        {"filters":[{"field":"_id","operator":">","type":"int","val":"__CURSOR__"}],"order":[{"col":"_id","type":"asc"}]}
    response:
      format: json
      items_path: $.data
    metrics:
      - name: tracker_1_atamo_i
        value_path: $.tracker_1_atamo_i
```

Before the request is built, every occurrence of `placeholder` in
`request.url` and `request.body` is replaced with the value persisted in
`file` (or `initial_value` if `file` doesn't exist yet, e.g. on first run).
After the poll, `file` is updated with the highest value found at
`cursor_path` across the extracted items — but only after any configured
storage write for that run succeeds, so a failed write is retried on the
next poll instead of silently advancing past unwritten data. The comparison
is numeric when possible and falls back to a lexicographic string compare
otherwise, so both numeric ids and ISO-8601 timestamps work as a cursor.

This mechanism is generic: any API that supports "give me records since X"
via a URL/body parameter can use it, not just Kizeo. Inputs without a
`state` block are completely unaffected — this is purely opt-in.

## Records with their own time

By default an input is a snapshot: each metric takes the first item that
matches, at the time of the poll. An API that returns a list of past readings
needs `response.record` instead: every item of `items_path` becomes a row, at
the time the item carries. JSON only.

```yaml
inputs:
  - name: meter_1
    state:
      file: /var/lib/api-poller/meter_1.json
      initial_value: "2026-01-01T00:00:00Z"  # where the first run starts
      overlap: 72h                           # read again behind the cursor
    request:
      url: https://api.example.com/v2/readings?point=METER_1&month=__PERIOD__&key=${METERS_API_KEY}
      timeout: 60s
      periods:
        unit: month                  # or day
        layout: "200601"             # Go time layout of the period start
        timezone: America/Santiago   # where periods start; default UTC
        placeholder: "__PERIOD__"    # default
    response:
      items_path: $[0].readings
      empty_status: [404]            # codes that mean "no records"
      record:
        ts_path: $.utc
        ts_layout: "2006-01-02T15:04:05"  # default RFC 3339
        ts_timezone: UTC                  # if the layout has no zone; default UTC
    metrics:
      - name: energy_exported
        value_path: $.exported
        labels: {unit: kWh}
```

- **The cursor is the newest record timestamp written**, so `cursor_path` is
  not used. Older records than the cursor minus `overlap` are dropped before
  writing, even if the API can only return the whole month.
- **`overlap` picks up corrections and late records.** The readings output
  leaves rows that did not change untouched, so repeating them costs no writes.
  A record corrected after the overlap has passed is not seen.
- **`request.periods` makes one request per period** between the cursor minus
  the overlap and now: one most of the time, two right after a month change,
  and as many as needed after an outage, up to 24.
- **`empty_status` covers a period that has no records yet.** If no period has
  any, the input fails: a wrong point would look the same.
- **It is all or nothing per input.** If a period fails, a record has no valid
  time, or two records have the same time, nothing of that input is written
  and the cursor stays.
- Without `state` only the current period is requested and every record is
  written each time.
- The `raw` column holds the record, not the whole response.

## Storage table shape

The PostgreSQL writer expects the target table to exist already, with this
generic row model:

- `ts timestamptz`
- `input_name text`
- `metric_name text`
- `value_double double precision null`
- `value_text text null`
- `value_bool boolean null`
- `value_json jsonb null`
- `value_type text`
- `labels jsonb`
- `labels_key text`
- `source_url text`

That keeps the collector general: each new API integration only changes YAML,
not the SQL table schema.

## Readings output

A `postgres_readings` output writes the same run to a table with the readings
layout of [`sql/readings/readings.sql`](sql/readings/readings.sql), the
contract other collectors also write to: one row per input and poll (or per
record, see above), keyed by
`(source, plant, device, subdevice, ts, record_key)`.

```yaml
readings:
  source: io_modules   # data stream: lowercase letters, digits and underscores
  plant: site_a
  raw: true            # keep each response body in the raw column

storage:
  outputs:
    - name: local_readings
      type: postgres_readings
      postgres_readings:
        host_env: PG_HOST
        port_env: PG_PORT
        user_env: PG_USER
        password_env: PG_PASSWORD
        database_env: PG_DB
        schema: bronze      # default
        table: readings     # default
        maps_table: maps    # default
        sslmode: disable    # default
```

Each row holds:

| Column | Value |
|---|---|
| `source`, `plant` | `readings.source`, `readings.plant` |
| `device` | the input name; `subdevice` and `record_key` are `''` |
| `ts` | the time the input was polled, or the record's own time; the same as in the samples table |
| `payload` | `{"fields": {metric: value}, "meta": {"url": requested URL}}`, values after `transform` |
| `protocol` | `http` |
| `raw` | the response body, or the record, as received, with `readings.raw: true` |
| `collector_version` | the version `-version` prints |
| `map_hash` | the map of the input, stored once in `maps_table` |

The map of an input is what turns a response into named values: the response
format, `items_path` and, for each metric, its name, `value_path`, `where`,
`scale`, `offset` and labels (units included). The request (URL, headers,
body) is left out, so secrets in headers never reach the table and a device
that moves to another address keeps its map. Labels are not repeated in every
row: they are in the map. Metric names must be unique within an input, as
they are the keys of `payload.fields`.

The output checks the table when it starts and refuses one that does not meet
the contract. A row written again with the same content is left untouched.
The maps table is optional: without it the rows still carry `map_hash`.

When an output cannot be built (a missing table, a missing env variable) or
written (the server is down), the other outputs still get the samples; the
run prints `init storage:` or `write storage:` with the output name, exits
with status 1 and does not advance cursors, so the next poll retries.

## Secrets in headers

`request.headers` values support `${VAR_NAME}` expansion from the process
environment, resolved at request time -- same indirection already used for
storage credentials (`host_env`, `password_env`, ...), applied to headers:

```yaml
headers:
  Authorization: "${SOLTEC_BASIC_AUTH}"
```

`SOLTEC_BASIC_AUTH` then only needs to exist in the deployed `.env` file (or
process environment), never as plaintext in the committed YAML. Values
without a `${...}` reference are used as-is, so this is opt-in per header.

### Secrets in the URL

Some APIs only take the key in the URL. `request.url` resolves `${VAR_NAME}`
references the same way, with these differences:

- The value is only put in the request. The rows (`payload.meta.url`,
  `source_url`), the printed samples and the errors keep `${VAR_NAME}`.
- An unset or empty variable is an error, and no request is made.
- Only the `${NAME}` form is replaced, so `?$filter=...` is left as it is. The
  value is inserted verbatim: encode it if it has reserved characters.
- Redirects to another server are refused, as they would carry the URL along.

Prefer a header when the API accepts it: a URL can still end up in the logs of
the server and of any proxy in between.

## Notes

- Paths support a small subset tailored for telemetry payloads:
  - `$.io.ai`
  - `$.aiValueScaled`
  - `$.items[0].value`
  - `$[0].items` (the document is an array)
- `where` runs against each item returned by `items_path`.
- If `items_path` is omitted, metrics are resolved against the whole document.
- For XML, paths are resolved relative to the root element, so `<response><roll>`
  is addressed as `$.roll`.

## Testing

```bash
go vet ./...
go test ./...
```

`cmd/api-poller/e2e_test.go` and `e2e_readings_test.go` build the binary and runs it like the systemd timer (`-config <file> -write-only`) against a fake HTTP device and a real PostgreSQL table with the layout of `psda.api_samples`. It covers a Soltec XML status page with basic auth taken from the environment, a Moxa E1240 JSON list with `items_path`, `where` and `transform`, a device rejecting missing credentials, and one unreachable device in a config with others. The readings tests create the tables of `sql/readings/readings.sql` and check the rows, the stored maps, and that the other output keeps its rows when the readings output is down or its table is missing.

**When an input fails** (device unreachable, HTTP error, bad payload), the other inputs of the same config are still polled and written, and their cursors advance; each failed input is printed as `run poller: input "<name>": <error>` and the run exits with status 1 so systemd marks it as failed. Before 2026-10-27 the first failure dropped the whole run.

They are skipped unless `API_POLLER_E2E_PG` points to a PostgreSQL server:

```bash
docker run -d --rm --name ap-e2e-pg -e POSTGRES_PASSWORD=e2e -p 127.0.0.1:55435:5432 postgres:17.9
API_POLLER_E2E_PG=postgres://postgres:e2e@127.0.0.1:55435/postgres go test ./cmd/api-poller
docker stop ap-e2e-pg
```

CI runs them with a PostgreSQL service and publishes the merged coverage (tests and binary) in the job summary.

## License

MIT. See [LICENSE](LICENSE).
