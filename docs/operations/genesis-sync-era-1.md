# Genesis sync, era 1: terra core v0.5.x

This branch builds the first of several era binaries. Each one executes the
range of columbus-5 history that its core generation actually ran, fetching
blocks from the p2p network itself and keeping every block it applies. This one
starts at the chain's own first block, 4,724,001, and halts when it reaches a
block it cannot apply — which is what an era boundary looks like from inside.

The goal is not the archive. It is the ability to serve commitment proofs for
historical heights, which requires an unbroken IAVL build from genesis. That is
a later run; this one produces the state and the block archive it will read.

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

**An `app.toml` must exist** at `$MANTLEMINT_HOME/config/app.toml`, even an
empty one. The configuration loader treats a missing file as an error.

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
the fact: moving between one store and two means syncing again. This binary
does not check that yet — set on a database that already holds its history in
one store, it would answer historical queries from an empty history store — so
the choice is the operator's to keep.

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
| 1 | configuration or startup failure | read the message; it names the variable |
| 2 | a block would not apply | most likely an era boundary — swap in the next era binary |
| 3 | the block feed stopped for good | the peer set can no longer serve this height |

Code 2 is the expected ending of a successful era run. The binary stops at the
first block whose execution it does not know, which is precisely where the next
era's binary takes over on the same database.

Shutdown is only ever taken between blocks. A `SIGTERM` mid-block completes
that block first, because the archive and the state are written at two separate
points and stopping between them leaves them at different heights.

---

## Resuming

Restarting picks up where the database left off; nothing needs to be passed.

At startup the binary compares how far the block archive goes against how far
the state goes and prints both. One height of difference is the interrupted
block and resumes normally. Anything else refuses to start, naming both heights
— an archive that is not a contiguous record cannot be replayed later, and
guessing which of the two is right hides the hole until the end of the run.

The p2p address book is written on shutdown, so a restart rejoins the network
through peers it already knows rather than rediscovering from scratch. The node
key is generated once and reused, which is the identity peers attach their
opinion of us to.

---

## What this run produces

- **`$MANTLEMINT_HOME/$MANTLEMINT_DB`** — the executed state, and its history
  unless `MANTLEMINT_COLD_DIR` is set.
- **`$MANTLEMINT_COLD_DIR/$MANTLEMINT_DB`** — the history, when it is set.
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
