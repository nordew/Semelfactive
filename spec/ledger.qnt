// The ground-truth ledger of plan 6.2 to 6.5: a double receives writes under a
// fault plan, holds them at a barrier, commits or drops them, and the harness
// declares the run quiesced. One run, one (service, op). Requests and keys are
// few, which is enough for two requests to meet on one key.
module ledger {
  pure val REQUESTS = 1.to(4)
  pure val KEYS = Set("order-1", "order-2")
  // F7 duplicate_delivery needs no fault here: by the owner's ruling of
  // 2026-12-28 a duplicating hop delivers one call twice, which is two receives
  // of one key. The double's plan of that name only holds the armed write before
  // its commit, the shape of a late commit with no delay, so that the harness
  // can switch the hop on.
  pure val FAULTS =
    Set("none", "kill_pre", "kill_post", "timeout_post", "http500_post", "timeout_late", "timeout_late_tail")
  // the writes that commit, then hold the response
  pure val COMMIT_FIRST = Set("kill_post", "timeout_post", "http500_post")
  // the writes that hold the request, then commit after release
  pure val COMMIT_LATE = Set("timeout_late", "timeout_late_tail")

  type Request = { key: str, fault: str, outcome: str, atBarrier: bool, released: bool }
  type Effect = { request: int, key: str, at: int }

  // request_log, with "unseen" for an id that has no row
  var log: int -> Request
  // the effect table. "at" is committed_at on the ledger database's clock.
  var effects: Set[Effect]
  var clock: int
  // ledger_time of the quiesced event, -1 before it
  var cut: int
  // history variables of the invariants: the requests whose commit succeeded and
  // the count per key in the previous state
  var accepted: Set[int]
  var previous: str -> int

  def observed(k: str): int = effects.filter(e => e.key == k).size()

  def hasEffect(r: int): bool = effects.exists(e => e.request == r)

  action init = all {
    log' = REQUESTS.mapBy(_ => { key: "", fault: "", outcome: "unseen", atBarrier: false, released: false }),
    effects' = Set(),
    clock' = 0,
    cut' = -1,
    accepted' = Set(),
    previous' = KEYS.mapBy(_ => 0),
  }

  // What every step does besides its own change. The ledger's clock does not move
  // by itself: only idle and quiesce move it, so a commit, its settling and the
  // quiesced event can all read one instant.
  action remember = previous' = KEYS.mapBy(k => observed(k))

  action sameTick = all {
    clock' = clock,
    remember,
  }

  action tick = all {
    clock' = clock + 1,
    remember,
  }

  // The "now > last_release + max_bound" half of quiescence is taken as given:
  // after the quiesced event the runtime sends nothing more.
  action receive(r: int, k: str, f: str): bool = all {
    cut == -1,
    log.get(r).outcome == "unseen",
    log' = log.set(r, { key: k, fault: f, outcome: "pending", atBarrier: false, released: false }),
    effects' = effects,
    accepted' = accepted,
    cut' = cut,
    sameTick,
  }

  // A commit needs a pending row (Store.Commit refuses any other). kill_pre
  // never commits, the late faults only after release. not(hasEffect(r)) is the
  // double committing each request once: Store.Commit has no such guard, it
  // checks only that the row is pending.
  action commit(r: int): bool = {
    val q = log.get(r)
    all {
      q.outcome == "pending",
      not(hasEffect(r)),
      or {
        and { q.fault == "none" or q.fault.in(COMMIT_FIRST), not(q.atBarrier) },
        and { q.fault.in(COMMIT_LATE), q.released },
      },
      effects' = effects.union(Set({ request: r, key: q.key, at: clock })),
      accepted' = accepted.union(Set(r)),
      log' = log,
      cut' = cut,
      sameTick,
    }
  }

  action barrier(r: int): bool = {
    val q = log.get(r)
    all {
      q.outcome == "pending",
      q.fault != "none",
      not(q.atBarrier),
      // only the commit-first faults hold a request that already has its effect
      q.fault.in(COMMIT_FIRST) iff hasEffect(r),
      log' = log.set(r, { ...q, atBarrier: true }),
      effects' = effects,
      accepted' = accepted,
      cut' = cut,
      sameTick,
    }
  }

  action release(r: int): bool = {
    val q = log.get(r)
    all {
      q.outcome == "pending",
      q.atBarrier,
      not(q.released),
      log' = log.set(r, { ...q, released: true }),
      effects' = effects,
      accepted' = accepted,
      cut' = cut,
      sameTick,
    }
  }

  // The double settles on every exit, and a restarted one settles what was left
  // (Store.SettleAll), so any pending request can settle at any stage: the
  // outcome follows the effect table.
  action settle(r: int): bool = {
    val q = log.get(r)
    all {
      q.outcome == "pending",
      log' = log.set(r, { ...q, outcome: if (hasEffect(r)) "committed" else "dropped" }),
      effects' = effects,
      accepted' = accepted,
      cut' = cut,
      sameTick,
    }
  }

  // "quiesced := no request_log row with outcome = 'pending'"
  action quiesce = all {
    cut == -1,
    REQUESTS.forall(r => log.get(r).outcome != "pending"),
    cut' = clock,
    log' = log,
    effects' = effects,
    accepted' = accepted,
    tick,
  }

  // time passes and nothing happens, so that a finished run is not a deadlock
  action idle = all {
    log' = log,
    effects' = effects,
    accepted' = accepted,
    cut' = cut,
    tick,
  }

  action step = {
    nondet r = REQUESTS.oneOf()
    nondet k = KEYS.oneOf()
    nondet f = FAULTS.oneOf()
    any {
      receive(r, k, f),
      commit(r),
      barrier(r),
      release(r),
      settle(r),
      quiesce,
      idle,
    }
  }

  // 6.4 "request_id uuid NOT NULL, -- one per HTTP request received"
  val everyEffectHasARequest =
    effects.forall(e => log.get(e.request).outcome != "unseen" and log.get(e.request).key == e.key)

  // 6.4 "outcome text NOT NULL -- committed | dropped | pending": dropped means
  // nothing was written
  val droppedHasNoEffect =
    REQUESTS.forall(r => log.get(r).outcome == "dropped" implies not(hasEffect(r)))

  // 6.4, the same line: committed means the effect is there
  val committedHasEffect =
    REQUESTS.forall(r => log.get(r).outcome == "committed" implies hasEffect(r))

  // 6.5 "quiesced := no request_log row with outcome = 'pending' ..."
  val pendingIsNeverQuiesced =
    cut != -1 implies REQUESTS.forall(r => log.get(r).outcome != "pending")

  // 6.5 "Grading before quiescence is the classic way to miss a late commit"
  val noCommitAfterQuiesced =
    cut != -1 implies effects.forall(e => e.at <= cut)

  // 6.5 "observed := count(effect rows) per (service, op, business_key)": rows
  // are only ever added
  val countNeverDecreases =
    KEYS.forall(k => observed(k) >= previous.get(k))

  // 6.4 "No unique constraint on business_key. The double must accept
  // duplicates": every accepted commit is a row of its own, two requests for one
  // key give two
  val doubleNeverDeduplicates =
    KEYS.forall(k => observed(k) == accepted.filter(r => log.get(r).key == k).size())

  // 6.3 F1 "kill_pre: request received, not committed"
  val killPreNeverCommits =
    REQUESTS.forall(r => log.get(r).fault == "kill_pre" implies not(hasEffect(r)))

  // 6.3 F5 "request held past the client timeout, committed later", F6 the same
  val lateCommitOnlyAfterRelease =
    effects.forall(e => log.get(e.request).fault.in(COMMIT_LATE) implies log.get(e.request).released)

  // 6.3 F2 to F4 "committed, response held / connection reset / HTTP 500": the
  // effect is there by the time the barrier is reached
  val postFaultsCommitBeforeTheBarrier =
    REQUESTS.forall(r =>
      and { log.get(r).fault.in(COMMIT_FIRST), log.get(r).atBarrier } implies hasEffect(r))

  // FALSE on purpose, not part of the checked set: it claims the double
  // deduplicates. The checker of this file must find two effects for one key.
  val wrongAtMostOneEffectPerKey =
    KEYS.forall(k => observed(k) <= 1)
}
