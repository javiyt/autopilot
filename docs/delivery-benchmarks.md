# Delivery outcome benchmarks (issue #146)

Validate savings against **actual delivery outcomes** rather than
optimizing an isolated token counter.

Enable with `delivery_bench.enabled: true` (`version: 1`). Default off:
no benchmark machinery runs, byte-identical behavior.

## Paired arms on identical inputs

`FormatDeliveryBenchmark` compares `baseline` and `optimized` arms over
ten covered scenarios on one pinned repository revision, identical issues,
models and acceptance gates:

- docs-fix, Go feature, multi-file refactor, security/high-risk,
  long logs, repeated reads, compaction, provider failover, blocked
  work, repair attempts.

Results (`BenchResult`) carry successes, failures, attempts, retries,
input/cache-read/cache-write/output tokens, compaction charges, elapsed
time, cost, observation mode and sample size — per arm, per scenario.
`RollupBenchResults` aggregates; `CostPerAcceptedMicro` divides total
cost (failed spend **included**) by accepted deliveries.

## Replay-only by default; real trials opt-in and budgeted

Offline CI runs the deterministic replay fixture (`Observed=false`,
labeled "projection (replay-only)" in every report). Real-inference
trials require `delivery_bench.allow_real_trials: true` and stay subject
to the existing cloud budget admission (#137). Diagnostics always label
which mode is active — never silently.

## Honesty rules

- **Failures are never excluded**: blocked work fails in both arms and
  the report shows `failures=1`; a benchmark that hides failed attempts
  is a false success.
- **Regressions are detected and reported**: `DetectBenchRegressions`
  flags per-scenario cost-per-accepted increases and lost successes
  (baseline success → optimized failure), plus unpaired arms. A net cost
  increase prints `NET COST: INCREASED` loudly.
- **Target ≠ gate**: the 30–50% cumulative input-token reduction is
  reported as `MET/MISSED` and explicitly labeled "a target, not a
  gate". Review, security judgment, verification, CI and merge gates
  are identical in both arms and never weakened to meet savings.
- **Observed vs projection separation** is a report contract: projections
  are labeled; sample sizes are printed.

## Rollout and rollback

`delivery_bench.rollout` lists profiles for conservative activation
(surfaced in `pi-autopilot doctor`). Rollback: set
`delivery_bench.enabled: false` — the ledger and CLI simply stop
participating; no delivery behavior depends on the benchmark.

## Metrics export

Results append to `deliverybench.jsonl` under the state dir
(`RecordBenchResult`/`LoadBenchResults`), digest-safe (no content or
prompts). Disabled configs write nothing.

## CLI

`pi-autopilot delivery-benchmark` prints the full paired report pinned
to the current checkout HEAD. Offline, zero spend, deterministic.

## Tests

`deliverybench146_test.go`: validation + diagnostics (replay-only and
real-trial labeling), ledger round-trip, rollup + accepted-cost with
failed spend, cost/success/unpaired regression detection, report
honesty (failures included, projections labeled, target framing, gate
equivalence), determinism, rollout flags.