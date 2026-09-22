---
title: "research: era-1 sync throughput and cold reads, single device"
type: research
date: 2026-09-22
data_sources:
  - lab host, era-1 binary (era/v0.5.x) syncing columbus-5 from genesis, single NVMe device — not yet run
---

# research: era-1 sync throughput and cold reads, single device

Goal: record the baseline that the tier split is judged against — era-1 sync
rate (R26), and the reads per block that would land on a cold device (R27) —
using the shipped single-store configuration on one NVMe device. U12 later runs
the two-device layout over the same height range and compares against this.

Status: protocol only. No run has been made; every table below is empty. The
run is disposable (plan, Operational Notes) and is discarded afterwards.

Plan: `docs/plans/2026-09-21-001-feat-tiered-storage-era-1-plan.md`, U2 and U12.

---

## 1. Rules

These follow §8 of `2026-09-19-provable-mantlemint-storage-footprint.md`.

- Every number carries its regime. Here that is always **era-1, single device,
  shipped configuration**, plus the height window it covers.
- Measured and derived values sit in separate tables. A derived value names the
  measured inputs it came from.
- No current-era constant is used for anything here. In particular the
  current-era 344 KB/block does not describe era 1 and must not be used to size
  this run.
- A window from the start of the range does not describe the end of it. Era-1
  block contents change over the range, so per-block figures are reported per
  window, not as one average.

## 2. Height range

The range is fixed at **[4,724,001, X]** and U12 reuses it unchanged.
4,724,001 is `initial_height` of the columbus-5 genesis, so the run starts from
a database initialised from genesis and nothing else.

### Choosing X

Era-1 bytes per block are **unmeasured**. X is therefore set by a short
calibration run before the baseline, not by estimate.

1. Initialise from genesis and sync the first 50,000 blocks
   (4,724,001 to 4,774,000) under the run conditions in §3.
2. Record `du -sb` of `$MANTLEMINT_HOME` (it holds the mantlemint database,
   history included, and the indexer's block archive) right after the first
   block has applied, and again at 4,774,000. Record the mantlemint database
   (`$MANTLEMINT_HOME/$MANTLEMINT_DB.db`) on its own as well.
3. Growth per block = (size at 4,774,000 − size after the first block) / 49,999.
4. Choose X so that
   `size after the first block + growth per block × (X − 4,724,000)`
   stays under **F × 200 GB**, where 200 GB is the lab NVMe, shared with the OS.
   **F = 50% is a proposal**, not a decision; confirm or change it before the
   run and record the value used. Round X down to a multiple of 1,000 so it
   ends on a report line (§4).

The projection is linear in a quantity that is not constant over era 1, and
LevelDB's on-disk size moves with compaction. The margin between F and a full
device is what absorbs that; it is not a measurement.

| Calibration (era-1, single device) | Value |
|---|---|
| Home size after first block (bytes) | |
| Home size at 4,774,000 (bytes) | |
| Mantlemint DB size after first block (bytes) | |
| Mantlemint DB size at 4,774,000 (bytes) | |

| Derived | Value | From |
|---|---|---|
| Growth per block, home (bytes) | | the two home sizes above |
| F | | proposal: 50% |
| X | | growth per block, F, 200 GB |

## 3. Run conditions to record

| Condition | Value |
|---|---|
| Binary commit (`git rev-parse HEAD` on `era/v0.5.x`, and the version line the binary logs at start) | |
| Device (model, capacity, filesystem, what else shares it) | |
| Host RAM, CPU | |
| Block source (`p2p`, or RPC/websocket endpoints) and peers used | |
| Per-block debug logging | on — shipped configuration |
| Restarts during the run (height, reason) | |

Per-block debug logging stays on because it is part of the configuration being
measured: `HeightLimitedDBConfig{Debug: true}`, the `[rollback-batch]` line from
`LevelBatch.Metric`, and the print in `ClearWriteHeight`. U12 must run with the
same logging for the comparison to hold.

## 4. The log line

Every 1,000 applied blocks the sync loop logs one line:

```
[sync] reads height=<H> blocks=<N> elapsed=<S>s blocks/s=<R> per_block: history=<h> backup_0=<b0> backup_1=<b1> backup_2=<b2> backup_other=<bo> validator=<v>
```

It follows the standard `log` prefix (date and time). It covers the window since the previous line, or, for
the first line, since the loop started. Counters are cumulative in the process;
the line carries their change over the window divided by `blocks`.

| Field | Meaning |
|---|---|
| `height` | last block of the window, flushed |
| `blocks` | blocks applied in the window |
| `elapsed` | wall time of the window, including any wait on the block source |
| `blocks/s` | `blocks / elapsed` |
| `history` | driver `Get`/`Has` calls at a non-zero height, i.e. reads that reach the `[2]` history prefix. Includes the validator reads and historical queries served over RPC; historical iteration is counted once per key it resolves. Excludes the backup lookups |
| `backup_0`, `backup_1`, `backup_2` | rollback backup lookups — one `Get` per key written — on keys with first byte 0 (current value), 1 (iterator index), 2 (history record) |
| `backup_other` | backup lookups on any other first byte, or an empty key; expected 0 |
| `validator` | `Get`/`Has` calls made by commit verification (`flushedChainData.Validators`) through its counted path. Each is also counted in `history`, because the view is branched at the last flushed height, which is non-zero. Only the `p2p` block source verifies commits; with RPC or websocket sources this is 0 |

The reads a split would move to the cold device are `backup_2` plus `history`.
`history − validator` is what is left when verification is taken out; with no
RPC query load it is historical reads made during block execution, if any.

A restart starts a new process: the counters return to zero and the first
window after it runs from the restart, so windows no longer end on multiples of
1,000. Record restarts in §3.

## 5. Results

All values: era-1, single NVMe device, shipped configuration. None yet.

### Blocks per second (measured)

One row per 50,000-block window, from the report lines it spans.

| Window | Wall time | Blocks/s | Notes |
|---|---|---|---|
| 4,724,001 – 4,774,000 | | | |
| … | | | |
| – X | | | |
| **Whole range** | | | |

### Cold reads per block, by source (measured)

| Window | history | of which validator | backup [0] | backup [1] | backup [2] | backup other |
|---|---|---|---|---|---|---|
| 4,724,001 – 4,774,000 | | | | | | |
| … | | | | | | |
| – X | | | | | | |
| **Whole range** | | | | | | |

### Derived

| Quantity | Value | From |
|---|---|---|
| Cold point reads per block, `backup_2 + history` | | the table above |
| Cold point reads per second at the measured rate | | the above × blocks/s |
