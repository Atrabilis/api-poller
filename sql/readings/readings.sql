-- Readings contract: the tables a postgres_readings output writes to.
--
-- One row per input and poll, or per input and record when the input has
-- response.record; the values of every metric of the input go in payload. The output checks the table when it starts:
--   * required: the six key columns, payload, and a primary key or unique
--     index on exactly (source, plant, device, subdevice, ts, record_key);
--   * optional: protocol, tags, raw, collector_version, map_hash and
--     ingested_at; a missing one is not written (the output says so);
--   * any other column must be nullable or have a default.
-- Schema and table names are configurable (schema, table, maps_table); these
-- are the defaults. The table may be partitioned (see the end of this file).
--
-- A row written again with the same content is left untouched; a row whose
-- content changed is replaced and gets a new ingested_at.

CREATE SCHEMA IF NOT EXISTS bronze;

CREATE TABLE bronze.readings (
  source            text        NOT NULL,             -- data stream: the config's readings.source
  plant             text        NOT NULL,             -- the config's readings.plant
  device            text        NOT NULL,             -- the input name
  subdevice         text        NOT NULL DEFAULT '',  -- '' (not used by this collector)
  ts                timestamptz NOT NULL,             -- time the input was polled, or the record's own time (UTC)
  record_key        text        NOT NULL DEFAULT '',  -- '' (not used by this collector)
  protocol          text,                             -- 'http'
  tags              jsonb,                            -- not used by this collector (NULL)
  payload           jsonb       NOT NULL,             -- {"fields": {metric: value}, "meta": {"url": ...}}
  raw               bytea,                            -- the response body (or the record) as received, with readings.raw: true
  collector_version text,                             -- collector version, e.g. v0.1.0+def1234abcd
  map_hash          text,                             -- map of the input that produced the row, see bronze.maps
  ingested_at       timestamptz NOT NULL DEFAULT now(), -- last write or correction
  PRIMARY KEY (source, plant, device, subdevice, ts, record_key)
);

-- Maps referenced by readings.map_hash, written once per new hash. A map is
-- what decides how a response becomes named values: response format,
-- items_path, record and, per metric, name, value_path, where, scale, offset and
-- labels (units live here, not in every row). The request (URL, headers,
-- body) is left out. map_hash = 'm1:' || hex of the first 16 bytes of
-- sha256 over the collector's compact JSON, which is content. jsonb reorders
-- keys, so compare maps as values, not by hashing content::text again.
-- Without this table the rows still carry map_hash; the maps are not stored.
CREATE TABLE bronze.maps (
  map_hash   text        PRIMARY KEY,
  source     text        NOT NULL,
  content    jsonb       NOT NULL,
  first_seen timestamptz NOT NULL DEFAULT now()
);

-- Values in payload.fields keep the metric names of the config. Numbers are
-- JSON numbers (whole ones as integers, after scale and offset); NaN and
-- infinities are the strings "NaN", "Infinity" and "-Infinity", which
-- PostgreSQL reads as double precision; text and booleans stay as such, and
-- values that are objects or arrays are stored as JSON.
--
-- Partitioned by source and then by year, the primary key already includes
-- the partition columns:
--
--   CREATE TABLE bronze.readings (...) PARTITION BY LIST (source);
--   CREATE TABLE bronze.readings__io_modules PARTITION OF bronze.readings
--     FOR VALUES IN ('io_modules') PARTITION BY RANGE (ts);
--   CREATE TABLE bronze.readings__io_modules__2026 PARTITION OF bronze.readings__io_modules
--     FOR VALUES FROM ('2026-01-01') TO ('2027-01-01');
