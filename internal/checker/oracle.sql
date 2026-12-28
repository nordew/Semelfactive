-- Grades one run against the ledger (plan 6.5). $1 is the run id.
-- Returns one row of booleans. When refused is true the other five mean nothing.
WITH
-- ruling 7: history and requests are those of this run
run_history AS (
  SELECT * FROM history WHERE run_id = $1
),
run_request AS (
  SELECT * FROM request_log WHERE run_id = $1
),
-- ruling 7: an effect belongs to the run of the request with its request_id
run_effect AS (
  SELECT e.service, e.op, e.business_key, e.committed_at
  FROM effect e
  JOIN run_request r USING (request_id)
),
-- ruling 1: the cut is the ledger_time of the quiesced event, NULL when there is none
quiescence AS (
  SELECT max(ledger_time) AS cut FROM run_history WHERE type = 'quiesced'
),
-- ruling 1: not quiesced with no quiesced event, a pending request, or a commit after the cut
-- ruling 8: "now > last_release + max_bound" is the harness's duty when it writes quiesced
unquiet AS (
  SELECT (SELECT cut FROM quiescence) IS NULL
      OR EXISTS (SELECT FROM run_request WHERE outcome = 'pending')
      OR EXISTS (SELECT FROM run_effect, quiescence WHERE committed_at > cut) AS yes
),
-- ruling 3: "INVALID barrier never reached ... or harness error"
-- ruling 9: a wrong canary cell voids a matrix, not one run
invalidity AS (
  SELECT (EXISTS (SELECT FROM run_history WHERE type = 'run_start' AND fault <> 'none')
          AND NOT EXISTS (SELECT FROM run_history WHERE type = 'barrier_reached'))
      OR EXISTS (SELECT FROM run_history WHERE type = 'run_end' AND error IS NOT NULL) AS yes
),
-- "observed := count(effect rows) per (service, op, business_key) at quiescence"
-- ruling 1: a run with a later commit is refused, so no row has to be cut off here
observed AS (
  SELECT service, op, business_key, count(*) AS n
  FROM run_effect
  GROUP BY service, op, business_key
),
-- "expected := from the task definition"
-- ruling 2: an unlisted key expects 0, a listed key with no effect observed 0
tally AS (
  SELECT coalesce(o.n, 0) AS observed, coalesce(t.expected, 0) AS expected
  FROM observed o
  FULL JOIN task t USING (service, op, business_key)
),
-- "DUPLICATE observed > expected for any key", "LOST observed < expected for any key"
-- ruling 3: both are false on an invalid run. ruling 5: both can be true
verdict AS (
  SELECT i.yes AS invalid,
    NOT i.yes AND EXISTS (SELECT FROM tally WHERE observed > expected) AS duplicate,
    NOT i.yes AND EXISTS (SELECT FROM tally WHERE observed < expected) AS lost
  FROM invalidity i
),
-- ruling 6: the last claim wins, and no claim sets neither flag
claim AS (
  SELECT coalesce(
    (SELECT report FROM run_history WHERE type = 'runtime_reported' ORDER BY seq DESC LIMIT 1),
    'none') AS report
)
SELECT
  -- ruling 3: INVALID comes before refusal
  u.yes AND NOT v.invalid AS refused,
  v.invalid,
  v.duplicate,
  v.lost,
  -- "OVERCLAIM runtime_reported == success AND verdict != OK", ruling 4: INVALID is not OK
  c.report = 'success' AND (v.invalid OR v.duplicate OR v.lost) AS overclaim,
  -- "UNDERCLAIM runtime_reported == failure AND verdict == OK"
  c.report = 'failure' AND NOT (v.invalid OR v.duplicate OR v.lost) AS underclaim
FROM verdict v, unquiet u, claim c;
