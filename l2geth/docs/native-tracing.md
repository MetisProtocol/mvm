# Native call tracing in l2geth

Use the built-in Go `callTracer` to record calls as l2geth executes blocks. The
archive is local to the node. It does not require a debug RPC endpoint or a
second execution of each transaction. Recording is off by default.

## Start recording

Append these flags to the usual full node or Rollup command. Choose a dedicated
directory on a volume with enough space for the entire recording.

```sh
geth --syncmode full \
  --vmtrace callTracer \
  --vmtrace.jsonconfig '{"path":"/data/metis/calltraces","withLog":true}'
```

The same flags work with `geth import`. The equivalent TOML settings are

```toml
[Eth]
VMTrace = "callTracer"
VMTraceJsonConfig = '{"path":"/data/metis/calltraces","withLog":true}'
```

| JSON setting | Default | Meaning |
| --- | --- | --- |
| `path` | required | Dedicated archive directory. Relative paths use the process working directory. |
| `onlyTopCall` | `false` | Keep the transaction root and skip nested frames. |
| `withLog` | `false` | Keep logs in their originating frames. A reverted subtree loses its logs. |
| `maxSize` | 100 | Target segment size in MiB. One large block can exceed it. |
| `queueSize` | 64 | MiB budget for one block and, separately, for the queue of completed blocks. |

Size zero selects the default. The queue holds up to 4,096 records. Accounting
includes retained inputs, outputs, topics, log data and estimated object sizes.
It is not a process memory limit. Encoding needs additional memory. Closed
segments stay on disk until the operator moves or deletes them.

Recording starts at the next executed block. A fresh full sync from genesis
provides the widest coverage. Skipped known blocks and receipt-only fast sync
do not produce calls. Light mode does not support recording. Reusing the same
chain database with `geth import` will skip blocks it already has.

## Read the archive

- `manifest.json` identifies the version, chain ID, genesis hash, initial head
  (`base`) and effective call tracer options. Changing the network or either
  call tracer option requires a separate directory.
- `trace-000001.jsonl`, `trace-000002.jsonl` and subsequent segments contain
  one JSON object per line in commit order. Keep the active segment in place.
- `checkpoint.json` gives the last synced segment, byte offset and canonical
  head. Consume through that offset for a durable prefix. The head can move
  backwards and can advance across a recorded gap.

A `block` record has `blockNumber` (decimal), `blockHash`, `parentHash`,
`canonical`, and `traces` in transaction order. Each trace contains `txIndex`
(a hex quantity), `txHash`, and the native RPC `result`. Identify a transaction
by **block hash and transaction index**. Different L1 queue messages can share
a transaction hash. A transaction with a failed receipt still has a trace.
Invalid blocks, rejected candidate transactions and unsealed work have none.

`canonical` describes the block when it was written. Keep side blocks available
for later promotion. Apply rows in order when building a canonical view.

| Event | Consumer action |
| --- | --- |
| `block` with `canonical: false` | Save the block without changing the head. |
| `block` with `canonical: true` | Append to the head. If `reorg` is present, remove `removed` in tip-first order down to `ancestor`, then apply `added` in ascending order. The new tip occurs once in `added`. |
| `rewind` | Roll back from `previous` to the indicated block. |
| `pause` | Mark this first missed block and its `reason`. The last recorded head remains unchanged. |
| `gap` | Reconcile `previous` and the current head with the chain. Intervening traces may be missing. |

Check for missing ancestors when a reorg extends beyond the recording period.
Archive writes and chain database commits are independent. Startup rejects an
incompatible or locked archive. During sync, an oversized trace, a full queue
or a disk error pauses recording and logs the error. The node continues
processing blocks. A writable archive records a pause on collection or queue
failure. A disk failure may leave only the node log.

The writer syncs roughly every five seconds, on rotation and during clean
shutdown. On startup it recovers complete rows after the checkpoint, truncates
an incomplete final line and records a gap if its head differs from the node's
head. Fix the cause of a pause and restart to resume. Missing history requires
separate replay with the original state and Metis transaction metadata.

Keep the manifest, checkpoint and active segment together. The writer refuses
to reuse segment numbers if the checkpoint is lost and older segments have
already been moved away. After an unclean shutdown the chain may re-execute
blocks already recorded. Apply the gap and deduplicate executions by block
hash and transaction index.

`geth import` attempts every input file and drains the writer before exiting.
It reports a nonzero status if any input failed or the archive was incomplete.
Already imported blocks remain in the chain database.

## RPC compatibility

`debug_traceTransaction`, `debug_traceBlockByHash`, `debug_traceBlockByNumber`
and the `debug_traceChain` subscription accept the same native call options.
For example, in the geth console use

```js
debug.traceBlockByNumber("0x100", {
  tracer: "callTracer",
  tracerConfig: {onlyTopCall: false, withLog: true}
})
```

RPC replays never append archive records. The native root's `gas` is the
transaction gas limit and `gasUsed` includes intrinsic gas and MVM-specific
accounting. Child frames include precompiles. Failed creations omit `to`.
Log `index` is block-wide and `position` counts preceding subcalls in the
frame. To reconcile repeated hashes, request a block by hash and compare the
transaction at its index. Replay reads the metadata from that block body.
A transaction hash lookup alone can identify only one occurrence. If the
parent state has been pruned, replay follows the requested branch and checks
each regenerated state root. It fails if the requisite history is unavailable
or the roots disagree.

The old JavaScript implementation is available as `callTracerLegacy`. Other
JavaScript tracers and the default structured opcode logger remain available.
Replay uses the actual block height for the historical Metis gas adjustments
at blocks 3,247,675 and 3,247,681.
