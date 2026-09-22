---
title: "research: era-1 sync throughput and cold reads, single device"
type: research
date: 2026-09-22
data_sources:
  - lab host, era-1 binary (era/v0.5.x) syncing columbus-5 from genesis, single NVMe device — not yet run
  - tools/hldratio against a stopped era-1 database (the store holding `[2]`) — not yet run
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
| `validator` | `Get`/`Has` calls made by commit verification (`flushedChainData.Validators`) through its counted path. Since `19bf942` these read at height 0, from the current-value records, so they are no longer part of `history`. Only the `p2p` block source verifies commits; with RPC or websocket sources this is 0 |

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

| Window | history | validator (not in history) | backup [0] | backup [1] | backup [2] | backup other |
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

## 6. Cold encoding ratio (U3)

Goal: measure how densely zstd with a trained dictionary encodes the history
records era 1 actually writes (R28), before U10 builds the overlay, and choose
U10's dictionary size and level from the result. The number this replaces is
the research proxy — ratio 2.13 at 112 KiB, `better` — which was measured on
current-era IAVL-node values. It is a different regime and says nothing about
era 1 (R30).

Status: tool built, not yet run. The table below is empty.

### Running it

`tools/hldratio` reads the store that holds the `[2]` history records:

- single store: the warm store, `$MANTLEMINT_HOME/$MANTLEMINT_DB.db`;
- two stores: the cold store, `$MANTLEMINT_COLD_DIR/$MANTLEMINT_DB.db`.

The node must be stopped. goleveldb takes the LOCK even for a read-only open,
so the tool cannot read a store a running node holds; it fails at once and
says so. It opens read-only and writes nothing, so it can run against the
§5 database between windows, or after the run and before it is discarded.

```
go run ./tools/hldratio -dir "$MANTLEMINT_HOME" -db "$MANTLEMINT_DB" \
    -regime "era-1, heights 4,724,001-<H>" [-train 16000] [-eval 50000] [-seed 1]
```

For a two-store database pass `-dir "$MANTLEMINT_COLD_DIR"`. `-regime` is
required and has no default; the tool refuses to run without it. It is printed
on the heading, on every table row and under the table, so a pasted result
cannot lose it. Put the height window in it: era-1 contents change over the
range (§1), so a result describes the heights the database had reached.

The tool walks every `[2]` record and counts them by kind: live (flag 0),
deleted markers (exactly the byte `{1}`), empty values, and anything else. It
reservoir-samples `-train + -eval` of the non-empty records with `-seed`, so a
run repeats exactly, and splits them into two disjoint sets. Dictionaries of
16, 112 and 512 KiB are trained on the live records of the training set
(`dict.BuildZstdDict`, tailored to `better`); everything is measured on the
evaluation set. Values are the raw stored bytes, `flag || value`, which is
what U10's overlay compresses. Each value is encoded on its own
(`EncodeAll`), without a frame CRC (KTD8). `best` is not measured: with a
dictionary it runs at about 0.2 MB/s for no ratio gain.

With fewer records than asked for, the records found are split in the same
proportion; the header prints the sizes actually used.

### Columns

| Column | Meaning |
|---|---|
| `regime` | the `-regime` label |
| `codec` | `snappy` (per value) or `zstd` |
| `dict` | none, or the requested size with the trained dictionary's actual length |
| `level` | `default` or `better` |
| `live c/o` | compressed / original over live records of the evaluation set — the number U10 is sized by |
| `live o/c` | its inverse, the form the 2.13 proxy is quoted in |
| `all c/o` | compressed / original over every non-empty evaluation record, deleted markers included. A one-byte marker grows under zstd, so this sits above `live c/o` |
| `overlay c/o` | U10's likely stored size: one envelope byte (KTD7) plus the smaller of encoded and raw, per record, over every non-empty evaluation record |
| `encode MB/s`, `decode MB/s` | original live bytes per second on one core, one value at a time. Every value is decoded and compared with its original |

Empty values are counted, never sampled, and appear in no ratio; U10 keeps them
raw. The snappy row is a proxy: goleveldb compresses whole 4 KiB blocks, not
single values, and the footprint research measured its on-disk factor at
about 0.774. It is there to show what per-value zstd gains over per-value
snappy, not to predict goleveldb's on-disk size.

A synthetic test database (not a measurement) showed dictionary encoding at
10–15 MB/s against about 50 MB/s without one, on ~800 B values: `EncodeAll`
resets the encoder's dictionary state for every value. Read the encode column
against the era-1 history write rate before choosing a dictionary size.

### Results

Measured 2026-09-22 with `hldratio` at `807b8e5`, read-only, against the
rung-1 database `/home/till/genesis-sync-rung1/home/mantlemint.db` after its
node was stopped. Regime of every row: **era-1, heights 4,724,001-4,724,021,
mostly genesis state written at 4,724,001**. This is not per-block churn: 20
blocks are a rounding error next to the genesis flush. Read these numbers as
"era-1 genesis state", not as "era-1".

- `[2]` records: 8,121,340 (601,005,451 B, avg 74.0 B); live 8,120,764; deleted
  markers 576; empty 0; other 0
- sample: train 16,000 (15,998 live), eval 50,000 (49,999 live, avg 74.2 B),
  disjoint; seed 1
- dictionaries trained at level `better`, `HashBytes` 6, inputs capped at
  32 KiB; frames without CRC, one value per frame

| codec | dict | level | live c/o | live o/c | all c/o | overlay c/o | encode MB/s | decode MB/s |
|---|---|---|---|---|---|---|---|---|
| snappy | - | - | 1.0053 | 0.995 | 1.0053 | 0.9912 | 390.5 | 861.8 |
| zstd | none | default | 1.0591 | 0.944 | 1.0591 | 0.9584 | 64.4 | 226.6 |
| zstd | none | better | 1.0526 | 0.950 | 1.0526 | 0.9552 | 16.7 | 194.6 |
| zstd | 16 KiB (16,503 B) | default | 0.7473 | 1.338 | 0.7473 | 0.6764 | 7.0 | 170.7 |
| zstd | 16 KiB (16,503 B) | better | 0.7477 | 1.337 | 0.7477 | 0.6773 | 4.9 | 195.7 |
| zstd | 112 KiB (48,478 B) | default | 0.7452 | 1.342 | 0.7452 | 0.6747 | 6.7 | 193.8 |
| zstd | 112 KiB (48,478 B) | better | 0.7462 | 1.340 | 0.7462 | 0.6760 | 4.6 | 183.0 |
| zstd | 512 KiB (48,478 B) | default | 0.7453 | 1.342 | 0.7453 | 0.6747 | 6.3 | 208.9 |
| zstd | 512 KiB (48,478 B) | better | 0.7463 | 1.340 | 0.7463 | 0.6761 | 4.6 | 201.8 |

| Derived | Value | From |
|---|---|---|
| U10 dictionary size | 16 KiB is enough; larger requests yield no smaller output and trained to at most 48 KB | the rows above |
| U10 level | `default`: same ratio as `better`, ~1.5x faster encode | the rows above |
| Encode rate at `default` with a dictionary | 6.3-7.0 MB/s, ~85-95k values/s | 74 B values |
| Expected cold bytes per history byte, **per value** | ~0.675 | `overlay c/o`; but see §7 — per value is the wrong comparison |

What this overturned: the plan sized the encoding on a 2.13x proxy measured on
current-era IAVL-node values averaging ~1 KB. Era-1 genesis values average
74 B, zstd without a dictionary is worse than raw on them, and the per-value
gain with a dictionary is ~1.48x against raw values. The level recommendation
(KTD8: `better`) was also wrong for this data.

## 7. On-disk size, per storage configuration

The per-value table above compares against raw values. What the cold device
actually stores is goleveldb blocks, which snappy compresses 4 KiB at a time,
keys included. So the question that decides the engine's compression setting
under the encoding is an on-disk one.

Measured 2026-09-22 on the same stopped rung-1 database, same regime (era-1,
heights 4,724,001-4,724,021, mostly genesis state). Every second `[2]` record
across the whole keyspace (key order kept, so block neighbourhoods stay
realistic) was written to four fresh goleveldb stores with tm-db-equivalent
options, then compacted (`CompactRange`) and measured with `du -sb`. The
dictionary was trained on every 500th value (14,834 samples, 50,181 B) at level
`better`; values were encoded at `default` through `db/coldenc` as U10 ships it.
100,000 values read back through the encoding matched the raw store.

- records: 4,060,670; raw key + value bytes: 511,526,113

| Store | Values | Engine compression | On disk (B) | vs. today |
|---|---|---|---:|---:|
| A | raw | snappy (today's cold store at encoding v0) | 262,217,453 | — |
| B | raw | none | 465,817,535 | +78% |
| C | zstd + dictionary, enveloped | none | 359,732,346 | **+37%** |
| D | zstd + dictionary, enveloped | snappy | 251,835,334 | **−4%** |

Consequences, applied in `b6ca987`:

- The engine under the encoding keeps snappy (`coldEngineCompression`). With
  compression off, the encoding stored 37% more than no encoding at all,
  because snappy over blocks also compresses the long, repetitive history keys,
  which a per-value encoding never sees. R20 / KTD11 ("the engine beneath is
  `NoCompression`") were wrong for this data.
- On era-1 genesis state the dictionary is worth ~4% on disk. Its value for
  later eras, whose values are larger (the current era averages ~1 KB, mostly
  wasm state), is unmeasured. With snappy beneath, the encoding is never worse
  than none.

A library defect found on the way: `dict.BuildZstdDict` (klauspost/compress
v1.17.11) panicked with `slice bounds out of range [-62006:]` in
`zstd.BuildDict` when trained on the *first* 16,000 values in key order (one
narrow key range, highly uniform), at both `default` and `better`. Trained on
values spread across the keyspace it succeeded. A trainer must sample across
the keyspace and must recover a panic from the builder.
