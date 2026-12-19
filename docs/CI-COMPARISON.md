# Compare matched CI jobs offline

Run from the repository root with Go. This synthetic example compares two invented jobs. It starts no CI jobs and measures no provider.

```sh
go run ./scripts/bench/compare blacksmith <<'CSV'
trial,workload,environment,cache,provider,job,result,queue_ms,run_ms
r1,test-aa92,linux-x64-v1,cold,plan,,,,
r1,test-aa92,linux-x64-v1,cold,blacksmith,b1,success,10,50
r1,test-aa92,linux-x64-v1,cold,tentmaker,t1,success,5,45
CSV
```

Replace `blacksmith` in both places to name another baseline. The example returns `Pass=true` and totals of 60 and 50 ms.

1. Freeze one plan row per globally unique trial before collecting results. Keep a separate record mapping workload IDs to commit, command, test count and inputs, and environment IDs to OS image, architecture, CPU and memory limits, toolchain and concurrency. Use measured `cold` or `warm` cache state. Only compare equivalent settings. The tool checks labels, so audit the underlying records.
2. Append one row per provider per trial, in any order. Use unique job IDs per provider and public labels only. Keep failures. A retry needs a new planned pair, leaving the original intact. Record `success`, `failed`, `cancelled`, `skipped` or `timeout`. Measure integer milliseconds from ready to start and from start through result using the same boundaries. Successful execution must take positive time. Leave both times blank for unavailable failure timings.
3. The built command exits 2 on invalid input including duplicates or conflicting labels. It exits 1 on missing, unplanned or unsuccessful jobs, any slower queue or execution, or all ties. Exit 0 requires a strict improvement and zero regressions across planned pairs. Each group reports nearest-rank p95 over successful pairs only. With fewer than 20 pairs this is the maximum. Check the sample count and all problems before drawing conclusions. No statistical significance or future performance is implied.
