---
name: tentmaker-lite
description: Use explicitly for small-model, read-only CI capacity triage. No setup or job changes.
disable-model-invocation: true
---
# Inspect one CI worker

Run `tentmaker status --lite --json` once. If unsupported, use `tentmaker status --json` locally. Missing worker data means unknown. Never infer capacity from a local budget.

- reported. Quote the free count at observation time. Check job labels and platform before predicting placement.
- full or no_capacity. Compare running jobs, kept sandboxes and executor limits in full status. Wait for a new observation. Never evict work.
- blocked, draining or paused. Report the hold. Do not resume, reconfigure or retry a job.
- Any other state or error. Report unknown capacity. Consult full status locally. Do not expose names, credentials or logs.

Return the observed state, one reason and one next check. Capacity cannot prove a job ran. Verify the exact revision and job result separately.
