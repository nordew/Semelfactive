CREATE TABLE IF NOT EXISTS effect (
  seq          bigserial PRIMARY KEY,
  service      text NOT NULL,           -- billing | mail | deploy
  op           text NOT NULL,           -- charge | send | release
  business_key text NOT NULL,           -- order id, message ref, release tag. Set by the workload.
  payload_hash bytea NOT NULL,
  request_id   uuid NOT NULL,           -- one per HTTP request received
  trace_id     text,
  committed_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
-- No unique constraint on business_key. The double must accept duplicates.

CREATE TABLE IF NOT EXISTS request_log (
  request_id  uuid PRIMARY KEY,
  run_id      text NOT NULL,
  received_at timestamptz NOT NULL,
  fault       text NOT NULL,
  barrier_at  timestamptz,
  released_at timestamptz,
  outcome     text NOT NULL              -- committed | dropped | pending
);
