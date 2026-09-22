# Genesis sync, era 1: terra core v0.5.5-oracle

This branch builds the first of several era binaries. Each one executes the
range of columbus-5 history that its core version actually ran, fetching
blocks from the p2p network itself and keeping every block it applies. This one
starts at the chain's own first block, 4,724,001, and halts when it reaches a
block it cannot apply — which is what an era boundary looks like from inside.

The goal is not the archive. It is the ability to serve commitment proofs for
historical heights, which requires an unbroken IAVL build from genesis. That is
a later run; this one produces the state and the block archive it will read.

## Which binary is which era

An era is the exact set of versions that executed a range of heights: terra
core, and the cosmos-sdk, tendermint, wasmvm and ibc-go it linked. Not a
major version. The branch this one came from was labelled "v0.5.x" and linked
classic-core v0.5.22 with its 2022 dependencies; from genesis it diverged
at block 4,724,493, about two hours into columbus-5.

This branch pins what columbus-5 launched with. The official validator
instructions (terra-money/classic-mainnet wiki, "Columbus-5 Upgrade
Instructions") say `git checkout v0.5.5-oracle`, with genesis time
2021-09-30T10:00:41Z -- the genesis document's own. That release links:

| module | version |
| --- | --- |
| terra core | v0.5.5-oracle (classic-core) |
| cosmos-sdk | terra-money/cosmos-sdk v0.44.0 |
| tendermint | terra-money/tendermint v0.34.12 |
| wasmvm | v0.16.0 |
| ibc-go | v1.1.0 |
| Go | 1.16 (terra's release image, `golang:1.16-alpine3.12`) |

The toolchain belongs in that table. Before height 5,701,000 the oracle takes
cross exchange rates as the weighted median of a ballot that is not sorted
again after conversion, so the result depends on the order `sort.Sort` left
tied votes in -- and Go 1.19 replaced `sort.Sort`'s algorithm. Built with Go
1.21, this same code and these same dependencies computed a LUNA/UST rate of
35.2996 where the chain has 35.3135, and diverged at block 4,724,493 (the
swap in block 4,724,492 minted a different amount). The era is therefore
built with Go 1.16, and the code carries the few backports that needs
(`lib/compat`). The era ledger records the Go version of every binary, and a
binary built with another Go opens a segment of its own.

Branches are named `era/<core version>`, tags `era-<core version>/<n>`, and
binaries `mantlemint-<core version>-<commit>`. The Makefile reads the core and
wasmvm versions from go.mod; nothing states them by hand.

The binary reads the same from its own build: the first log line carries
`era=` and every linked era module, and cannot disagree with what was linked.

### The era ledger

The database records which binary applied which heights. A segment opens at
the first block a binary applies after a different one (or none) applied the
block before, and is written in that block's batch: it commits with the block
and a rollback takes it away. The binary that wrote genesis is recorded too.
With the node stopped:

```sh
mantlemint era-ledger            # table
mantlemint era-ledger -json      # for tooling
```

This is the record of which versions have to be applied at which heights. It
travels with the database, so it is as true as the state it describes.

---

## Before you start

**Storage is a precondition, not a consequence.** Measured, and both are
needed on the same machine:

| | per block | across 25.7M heights |
| --- | --- | --- |
| block archive (indexer) | ~24.8 KB | **~640 GB** |
| mantlemint state | ~164 KB | **~5 TB** |

The per-block archive figure comes from 20 early-era blocks and is soft; the
state figure is from a larger sample. Provision generously — running out at
height 20,000,000 means starting over.

**Memory: at least 32 GB.** The first block costs ~24.8 GB of resident memory
and about 37 minutes, once. See "What the first hour looks like" below. A
machine with less will be OOM-killed partway through and leave nothing usable.

**The genesis document** is the real columbus-5 genesis, 1.31 GB, with
`initial_height: 4724001`. It is public. The binary logs its SHA-1 at startup;
record it.

**An `app.toml` must exist** at `$MANTLEMINT_HOME/config/app.toml`, and it
must not be empty. The configuration loader refuses a missing file, and an
empty one gets as far as the API server and then panics: the SDK's
`config.GetConfig` asserts `telemetry.global-labels` is a list, and the
server needs `api.address`. Use the SDK's default, as `WriteConfigFile`
writes it, with `api.address` set to where the LCD should listen.

---

## Archive peers

Ordinary peers prune. Syncing from chain start needs a node that has not, and
exactly two are known:

```
cba81bdeaed415b1fc289d6c11b239a1bc853f67@169.155.169.234:26656
868afe004978e0e8db11a0c2d1d13bc7c9f46445@169.155.171.131:26656
```

Both advertise `base 4724001`. Verified 2026-09-20: one of them served block
4,724,001 to this binary, whose commit verified against the 130 genesis
validators.

**Configure them as persistent peers, never as seeds.** Seeds are dialled only
while the address book is empty, so an archive node set as a seed is contacted
once at most and then never again. This is not a preference — it is the
difference between a sync that works and one that appears to hang. An earlier
reading of these same peers as "unreliable" was this mistake and nothing else.

If dialling fails with `auth failure: conn.ID (...) dialed ID (...) mismatch`,
the node ID and the address do not belong together. The error names both.

---

## Configuration

```sh
export MANTLEMINT_HOME=/data/mantlemint
export MANTLEMINT_DB=mantlemint
export INDEXER_DB=indexer
export CHAIN_ID=columbus-5
export GENESIS_PATH=/data/columbus-5-genesis.json
export DISABLE_SYNC=false

export BLOCK_SOURCE=p2p
export P2P_PERSISTENT_PEERS=cba81bdeaed415b1fc289d6c11b239a1bc853f67@169.155.169.234:26656,868afe004978e0e8db11a0c2d1d13bc7c9f46445@169.155.171.131:26656
export P2P_LISTEN_ADDRESS=tcp://0.0.0.0:26656   # optional

mantlemint --x-crisis-skip-assert-invariants
```

`RPC_ENDPOINTS` and `WS_ENDPOINTS` are not needed under `BLOCK_SOURCE=p2p`;
there is no RPC node in this deployment, and no public RPC reaches deep enough
to serve these heights anyway.

`--x-crisis-skip-assert-invariants` matters: without it, `x/crisis` walks every
module's invariants over the whole genesis state and adds three quarters of an
hour before the first block.

`P2P_BLOCK_PROTOCOL_VERSION` exists but should stay unset. It overrides the
advertised block protocol, which is a compile-time constant of the linked
tendermint. A mismatch there produces zero peers and no other symptom, which is
why the override exists at all.

### History on its own device

```sh
export MANTLEMINT_COLD_DIR=/history/mantlemint   # optional
```

Unset, everything lives in one store under `MANTLEMINT_HOME`, exactly as it
always has: one database, one write per block.

Set, the state's history — every past version of every key, which is most of
the ~5 TB — moves into a second store of the same `MANTLEMINT_DB` name inside
this directory. Put it on the spinning-disk device and keep `MANTLEMINT_HOME`
on NVMe. Block execution reads only the current state, so the NVMe carries the
sync and the disks take the history writes and their compaction. Historical
queries are what read the disks.

Each block is written to the history store first and the state second, so a
crash between the two leaves history one block ahead, which the next start
re-applies. Pointing `MANTLEMINT_COLD_DIR` at the state's own directory is
refused, naming both paths.

Choose once, before the first start. A database is not split or joined after
the fact: moving between one store and two means syncing again. The binary
records the choice in the database on its first start and holds you to it: a
database that keeps its history in one store refuses to start with
`MANTLEMINT_COLD_DIR` set, and a two-store database refuses to start without it
or with a cold store from another run. Both refusals happen before any block is
fetched, exit 1, and name what to change.

**Memory with two stores.** Each store opens with the same engine settings a
single store uses: a 64 MiB write buffer, allocated at once, and a block cache
of up to 1 GiB, which fills only as blocks are read. Two stores therefore cost
64 MiB more from the start, and up to 1 GiB more once historical queries warm
the history store's cache. That cache is deliberate: historical queries are the
reads that go to the disks, and it is what keeps repeated ones off them. Next to
the ~25 GB the first block needs, this does not change what to provision.

### The block archive on the history device

`MANTLEMINT_COLD_DIR` moves the state's history, but not the block archive. The
archive is its own database, always at `$MANTLEMINT_HOME/indexer.db/` — the
directory name is fixed; `INDEXER_DB` is read but not used for it — and at
~640 GB across the full range it does not belong on the NVMe either. Everything
under `MANTLEMINT_HOME` is:

| Entry | Holds | Device |
| --- | --- | --- |
| `mantlemint.db/` | current state, key index, topology | NVMe |
| `indexer.db/` | the block archive, nothing else | spinning disks |
| `data/` | wasm blobs | NVMe |
| `config/` | `app.toml` | either |

Put the archive on the history device by making `indexer.db` a link into it,
before the first start:

```sh
# the spinning-disk volume is mounted at /history
mkdir -p /history/indexer.db /history/cold
ln -s /history/indexer.db "$MANTLEMINT_HOME/indexer.db"   # or: mount --bind
export MANTLEMINT_COLD_DIR=/history/cold
```

Link or bind-mount a directory on the volume, rather than mounting the volume's
root at `indexer.db`: a freshly made ext4 filesystem has `lost+found/` at its
root, which would then sit inside the database directory. The database creates
its directory on the first start, so the link has to exist before then; moving
the archive later means stopping the node and copying the whole directory.

With both on the spinning disks, every block makes two synchronous writes there
— the archive first, then the history — before the state commits on the NVMe.
At ~10 ms per synchronous write that bounds the sync near 50 blocks per second.
If the sync runs slower than expected, measure those two writes first.

What stays on the NVMe is the current state (tens of GB for the full chain, an
estimate) and `data/`, whose size across era 1 has not been measured.

### A dictionary for the history store

**Not in this era's binary.** The dictionary trainer needs a klauspost/compress
that Go 1.16 cannot build, so `mantlemint train-dictionary` refuses with a
message and this era stores history without a dictionary: every value raw
behind its envelope byte, under the cold store's snappy block compression,
about 4% larger than with one. `MANTLEMINT_COLD_INIT_DICT` still works with a
dictionary trained elsewhere. The rest of this section describes the
mechanism for eras built with a newer toolchain.

A two-store database compresses its history with zstd and a trained
dictionary. **Values written before a dictionary exists stay raw for good**:
nothing already stored is ever rewritten. So bring a dictionary to the first
start, not afterwards.

**Producing one.** Train it on a database that already holds era-1 history — a
lab run is enough — with the node that owns that database stopped:

```sh
mantlemint train-dictionary -home /lab/mantlemint -db mantlemint -out /data/era-1.dict
```

Add `-cold-dir` when the lab database has two stores; the history is read from
there. Export opens the database read-only and writes nothing to it, and it
never overwrites an existing file. The dictionary carries ID 1 unless `-id`
says otherwise. Then, for the first start of the production database only:

```sh
export MANTLEMINT_COLD_INIT_DICT=/data/era-1.dict
```

It is registered when the two-store database is created, before the genesis
flush, so history is compressed from the first write. Every later start refuses
it, naming the variable: unset it once the database exists. The database keeps
the dictionary itself, in the history store, so the file is not needed again.

**Rotating.** When the data has drifted from what the dictionary was trained
on, stop the node and, with the node's own variables set:

```sh
mantlemint train-dictionary
```

This samples 16,000 values from across the whole history store, trains a
dictionary, and registers it under the next ID — the history store first, then
the state store. The node compresses new history with it from its next start.
Everything written earlier keeps decoding: every stored value names the
dictionary it was compressed with, and the history store keeps every dictionary
it was ever given, so it can be read without the state store. `-dict <file>`
registers a dictionary trained elsewhere instead (zstd's own trainer measured
about 4% better), under the ID it carries, which must be above every registered
one. How often era 1 drifts enough to be worth a rotation is not known.

It refuses, exit 1, naming why: a running node (`the mantlemint node must be
stopped` — the store is locked even for reading), a single store, and a
two-store database created before history was compressed. A mistyped command
line exits 2. A crash in the middle of a registration is harmless: the next
start finds the dictionary in the history store only, finishes registering it,
and says so in the log. No value can have been written with it before then.

If training fails with `the dictionary builder panicked`, the zstd library's
trainer tripped over its sample. It did this on real era-1 data trained from
one narrow key range; sampling across the whole history avoids that. Try
another `-seed` or a larger `-samples`.

**What it is worth.** On era-1 genesis state the dictionary saved about 4% on
disk, next to the store's own block compression. For later eras, whose values
are larger, the gain is unmeasured. It is worth doing, and was not measured
to make the store larger anywhere, but nothing depends on it.

---

## What the first hour looks like

This surprises people, so it is written down rather than discovered:

| | duration | what is happening |
| --- | --- | --- |
| genesis parse | ~9 s | reading and validating 1.31 GB |
| `InitChain` | ~2.3 min | 19 modules materialise the columbus-4 export into a cache |
| **block 4,724,001** | **~37 min** | the first `Commit` writes that entire cache to disk |
| blocks 4,724,002+ | milliseconds each | ordinary block execution |

During those 37 minutes the process shows ~400% CPU, climbing memory up to
~24.8 GB, and **zero disk writes**. It looks hung. It is not. Memory drops back
to a few hundred megabytes the moment the commit lands.

This is a one-time cost, not a per-block cost. The memory lives in the
cosmos-sdk `cachekv` store, upstream of anything in this repository; disabling
mantlemint's own rollback layer moves it by about 5%.

---

## Exit codes

| code | meaning | what to do |
| --- | --- | --- |
| 0 | clean shutdown | nothing; SIGTERM was honoured between blocks |
| 1 | configuration or startup failure | read the message; it names the variable. A refused pairing of stores (`MANTLEMINT_COLD_DIR` set or unset against what the database records) is here too |
| 2 | **the process crashed** — a Go panic or a fatal runtime error, such as running out of memory | handle exactly like 5. Do not swap binaries. Read the panic at the end of the log, fix what caused it, restart this binary |
| 3 | the block feed stopped for good | the peer set can no longer serve this height |
| 4 | a block would not apply, and the previous block was rolled back cleanly | most likely an era boundary — swap in the next era binary |
| 6 | **divergence** — the next block's header disagrees with what this binary computed (`LastResultsHash`, `ValidatorsHash`, `NextValidatorsHash` or `ConsensusHash`); the block before was rolled back | at a known upgrade height, this is the era boundary: swap in the next era binary. At any other height this binary executes some earlier block differently from the chain, and a later binary will not fix it: find out which, starting from the era ledger |
| 5 | **storage fault** — a store could not be written (history, state or block archive), a rollback failed, or at startup the stores do not agree on how far the sync got | do not swap binaries. Read the message: it names the step, the heights and what to do. Fix the fault, then restart this same binary |

**The value of "a block would not apply" changed from 2 to 4.** Any
automation that swaps binaries on status 2 must be changed to key on 4, and
must treat 2 as a crash. Go's runtime exits with 2 on every unrecovered panic,
so under the old numbering a panic in the storage code told the operator to
swap binaries — and a different binary re-applying a block the storage layer
failed on is one of the ways the history store ends up holding records no
block wrote. (Status 2 before anything is logged can also be a command line
`pflag` could not parse; the message says so.)

A process killed by the kernel's OOM killer does not exit with any of these:
the shell reports 137 (128 + SIGKILL). Treat it like 2.

Code 4 or 6 is the expected ending of a successful era run. The binary stops
at the first block whose execution it does not know -- as a block that fails
to apply (4), or, more often, as a header that disagrees with what it
computed for the block before (6) -- rolls the block before it back, and
exits; the next era's binary takes over on the same database by applying
that rolled-back block again. If the rollback itself fails, the exit is 5,
not 4, and the message names the block that failed and the heights the
rollback was moving between: the stores may then be at different heights,
and a different binary is the wrong thing to start.

Shutdown is only ever taken between blocks. A `SIGTERM` mid-block completes
that block first, because the archive and the state are written at two separate
points and stopping between them leaves them at different heights.

---

## Resuming

Restarting picks up where the database left off; nothing needs to be passed.

At startup the binary compares how far each store goes and prints them. Each
block is written in a fixed order — the block archive, then the history store
(when `MANTLEMINT_COLD_DIR` is set), then the state — and a rollback undoes the
state before the history. So a run that stopped anywhere, cleanly or not,
leaves the archive at most one height ahead of the state and the history store
between the two. Those states resume. Anything else refuses to start with
status 5, and the message names all three heights: the block archive (A), the
history store's watermark (C) and the state (S).

With one store there is no C, and only the archive and the state are compared,
as before.

### What resumes

| archive A | history C | state S | what happens |
| --- | --- | --- | --- |
| S | S | S | resumes |
| S+1 | S | S | resumes; block S+1 is applied again (a crash between the archive and the history, or an era boundary's rollback) |
| S+1 | S+1 | S | resumes; block S+1 is applied again, **checked** (below) |
| empty | S or S+1 | any | resumes; a fresh archive. S+1 is checked the same way |

A database where no block has committed yet — the 37 minutes of the first
block — has an empty archive, the history store's *genesis marker* at
4,724,001 and the state at 4,724,000. It resumes: genesis is written again
with the same binary and the first block is fetched again.

### The check at S+1

When the history store is one block ahead of the state, it holds history for a
block whose state never committed. The resumed run applies that height again
and must write exactly the same records there: history the crashed run wrote
and the resumed run does not would stay, and would answer historical queries
wrongly with no error. So:

- **At startup**, the binary must be the one that wrote that block (version
  and commit, as logged on the first line). Refused otherwise, naming both
  binaries: restart with the one named, let it finish that block, and switch
  binaries only afterwards. The same holds for the genesis marker while no
  block has committed; there the refusal happens before genesis is written
  again, and the alternative is to delete all three stores and start from
  genesis, losing only genesis.
- **When the block arrives**, its hash must be the one the history store
  recorded. Refused otherwise, before anything is written for it, naming both
  hashes. Find out which block is canonical. If the block source is serving
  the wrong one, point it at a source that serves the recorded hash and
  restart. If the history is from the wrong block, it cannot be repaired in
  place: restore all three stores from one backup taken below that height, or
  sync again.

The hash check is waived for the genesis marker: while it is there no block's
history has landed, so no block's records can be left behind.

### What refuses, and what to do

| refusal (in the message) | what it means | what to do |
| --- | --- | --- |
| the archive is more than one height ahead of the state | the stores are not from the same run | restore all three stores from one backup, or sync again |
| blocks were applied to the state without being archived (A < S) | the archive has a hole a later replay stops at | restore from one backup, or sync again |
| the history store has no watermark | it is not this database's history store, or it lost its watermark | check `MANTLEMINT_COLD_DIR`; if it is right, restore from one backup |
| the write order was inverted (A < C) | one store was replaced or restored from a different point than another | restore all three from one backup |
| heights … have state and no history (C < S) | a history hole; no crash leaves this, so the history store is older than the state | restore both from one backup, or sync again |
| the history store is N heights ahead of the state (C > S+1) | different runs, or a rollback's history half was lost | restore both from one backup, or sync again |
| written by a rollback, at S+1 | cannot tell which block or binary wrote the history at S+1, so the check above is impossible | restore from a backup taken below that height, or sync again |
| another binary / another hash at S+1 | see the check above | as above |

None of these is repaired by guessing which store is right: guessing hides the
hole until the end of a multi-week run.

The p2p address book is written on shutdown, so a restart rejoins the network
through peers it already knows rather than rediscovering from scratch. The node
key is generated once and reused, which is the identity peers attach their
opinion of us to.

---

## What this run produces

- **`$MANTLEMINT_HOME/$MANTLEMINT_DB`** — the executed state, and its history
  unless `MANTLEMINT_COLD_DIR` is set.
- **`$MANTLEMINT_COLD_DIR/$MANTLEMINT_DB`** — the history, when it is set.
- **the era ledger**, inside the state: which binary applied which heights.
  `mantlemint era-ledger` prints it.
- **`$MANTLEMINT_HOME/indexer.db`** — the block archive: every applied block
  with its BlockID, as snappy-compressed JSON. Verified readable by the modern
  (cometbft 0.38) tree, so the later IAVL tree run can replay from it rather
  than refetching from the two archive peers.

The archive is self-sufficient: the commit proving height H is the `LastCommit`
of block H+1, which is in the same archive. Nothing else has to be kept.

---

## Verifying the peer path without a full sync

The feed can be exercised against the live network on its own, which takes
seconds rather than an hour:

```sh
LIVE_PEERS=cba81bdeaed415b1fc289d6c11b239a1bc853f67@169.155.169.234:26656 \
LIVE_GENESIS=/data/columbus-5-genesis.json \
go test -count=1 -run TestAgainstLivePeers -timeout 10m -v ./block_feed/p2p/
```

It joins the network, finds a peer that retains chain start, fetches block
4,724,001 and verifies its commit against the genesis validator set. If this
fails, a full sync will fail the same way and much more slowly.
