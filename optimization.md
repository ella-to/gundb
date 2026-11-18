# gundb optimization plan

This document proposes the next round of optimizations for gundb as a relay for a high-traffic network, ranks them from easy wins to not worth doing, and gives a plan to stress test the result. It is written so that another engineer or LLM can pick up any item and implement it without the original investigation.

It continues from [report.md](report.md), which covers the 14 optimizations already made. Where a number is marked "prototype", the change was built and measured in a scratch copy and then thrown away.

**Status:** E1–E5, E6 part 1, E8–E11, M1–M6 are implemented on the branch `optimize`. E6 part 2, E7 and M7 part 1 were built and dropped, since they measured no gain. E12 was measured first and not done. The rest is not started. The results, and why each item was kept or dropped, are in [report.md](report.md#round-2-the-relay-under-load).

## Contents

- [Summary](#summary)
- [Answers to the specific questions](#answers-to-the-specific-questions)
- [Where the time and memory go today](#where-the-time-and-memory-go-today)
- [How to work on an item](#how-to-work-on-an-item)
- [Tier 1: easy wins](#tier-1-easy-wins)
- [Tier 2: medium](#tier-2-medium)
- [Tier 3: hard, high payoff](#tier-3-hard-high-payoff)
- [Tier 4: not worth doing now](#tier-4-not-worth-doing-now)
- [Suggested order](#suggested-order)
- [Stress test plan](#stress-test-plan)
- [Appendix A: reproduce the measurements](#appendix-a-reproduce-the-measurements)
- [Appendix B: prototype code](#appendix-b-prototype-code)

## Summary

The relay is no longer limited by JSON or by the merge logic. Measured end to end on Linux with 10,000 connected clients, one write or one read costs about 22 µs of relay CPU, while the in-process benchmark of the same write (`BenchmarkHandlePut`) costs 4 µs. The other 18 µs are system calls, goroutine scheduling, the WebSocket library and the garbage collector. Memory is limited by the connection, not the data: every idle client costs 34.5 KiB and three goroutines.

That decides the ranking:

1. **Cut per-message overhead around the socket** (Tier 1 and 2): context registration in the WebSocket library, goroutine wake-ups, one system call per message, string scanning in the encoder, false sharing and global locks.
2. **Cut per-connection memory** (Tier 2 and 3): goroutines, timers and buffers per client. This decides how many clients one machine holds.
3. **Cut what the garbage collector has to look at** (Tier 2 and 3): the dedup table, the subscription index and map-based nodes.
4. **Skip JSON v2 as a drop-in, arenas, SIMD and a hand-managed heap** (Tier 4): each addresses a few percent of the relay's CPU at most, and most carry real risk.

Prototypes of five Tier 1 items together cut relay CPU per read by 10% and per write by 5%, and allocations per write by 32%. The larger gains are in Tier 2 and 3, and those are estimates until built.

| Tier | Items | What they buy | Evidence |
|---|---|---|---|
| 1. Easy | E1–E12 | 10–20% less CPU per message, 30–95% fewer allocations on hot paths, bounded tail latency | measured or prototyped |
| 2. Medium | M1–M9 | 20–40% less CPU on reads and fan-out, about a third less memory per connection, a dedup table the GC ignores | profiles; gains estimated |
| 3. Hard | H1–H5 | 5–10× more connections per machine, 20–30% less CPU per write, write scaling across relays | design level |
| 4. Not now | N1–N13 | 0–2%, or risk without gain | measured where possible |

## Answers to the specific questions

| Question | Short answer | Where |
|---|---|---|
| Will the JSON v2 marshaler and unmarshaler speed things up? | Barely. The wire path already uses `encoding/json/jsontext` (v2's tokenizer) and a hand-written encoder. In Go 1.27 `encoding/json` already runs on the v2 engine, so calling v2 with v1 behavior measures the same. One place gains 2×: decoding into `any` in `toTree`. | E11, N1 |
| Arena memory? | No. `arena` is still an experiment in Go 1.27 (off by default, not covered by the compatibility promise), and decoded strings outlive the frame because they are stored, which is exactly what arenas cannot handle. | N2 |
| SIMD? | Not the `simd` package (also an experiment). A portable 8-bytes-per-step scan gives 4× on the one loop that matters, `js.plain`, which is 11% of read CPU. | E4, N3 |
| Manage memory ourselves so the GC does not run? | Not literally. What works in Go: allocate less, tune the GC, and make the large long-lived structures free of pointers so the GC skips them. Pebble already keeps stored data outside the Go heap. | E8, M2, M8, H3, N5 |
| Pools? | Yes, in specific places: the encode buffer and the peer queue array. The decoders and read buffers are pooled already. | E2, E5 |
| WebSocket pooling? | Client connections cannot be pooled: each client holds one long-lived socket. What can be shared is per-connection resources (goroutines, timers, buffers). Between relays, several parallel connections do help. | M6, M9, H1, N6 |
| DNS pooling? | No effect. The relay resolves names only when it dials its few configured peers. | N7 |
| Can it be made faster at all? | Yes: about 10–20% from Tier 1, more from Tier 2, and a different order of magnitude in connection count from H1. | below |

## Where the time and memory go today

### Setup

- Apple M4 Max, 16 cores, Go 1.27.4.
- Load tests ran in a Linux arm64 VM (kernel 7.0, 16 CPUs) on that machine, with [loadtest](loadtest/main.go): the relay in a child process with `GOMAXPROCS=8`, the load generator in the parent with the other 8 cores, over loopback, in-memory store, 100-byte values.
- macOS numbers are given only for micro-benchmarks. Its system calls and thread wake-ups cost several times what Linux's do, so macOS profiles overstate both.
- In Go 1.27 these experiments are on by default: `jsonv2`, `greenteagc`, `sizespecializedmalloc`. `arenas` and `simd` are off.

### Load test baseline (Linux)

| Users | Phase | Throughput | Relay CPU | CPU per operation | p99 |
|---|---|--:|--:|--:|--:|
| 1,000 | write | 178,000 puts/s | 2.9 cores | 16 µs | 20 ms |
| 1,000 | read | 346,000 gets/s | 5.5 cores | 16 µs | 17 ms |
| 10,000 | write | 177,000 puts/s | 4.0 cores | 22.6 µs | 133 ms |
| 10,000 | read | 236,000 gets/s | 5.3 cores | 22.5 µs | 92 ms |
| 10,000 | fan-out | 100,000 deliveries/s | 1.1 cores | 11 µs per delivery | 41 ms |

Two things about these numbers:

- **The load generator is the limit, not the relay.** The relay used 4 to 5.5 of its 8 cores, and throughput is the same at 1,000 and 10,000 users. Read "CPU per operation", not "operations per second". The [stress test plan](#stress-test-plan) fixes this.
- **Latency is closed-loop.** Each simulated user waits for its answer before sending again, so the percentiles hide queueing (coordinated omission).

### Memory per idle connection

Every connected client costs 17.9 KiB of live heap and 34.5 KiB of Go memory, and 3 goroutines. 10,000 clients hold 350 MiB; 1,000,000 would need 35 GiB before any data.

| Part | Per connection | Source |
|---|--:|---|
| `net/http` write buffer, kept by the WebSocket after the upgrade | 4.6 KiB | `bufio.NewWriterSize` |
| `net/http` read buffer, same | 3.3 KiB | `bufio.NewReaderSize` |
| The upgrade request, kept alive while the handler runs | 2.1 KiB | `net/http.(*conn).readRequest` |
| Contexts: the peer's, the writer's, and those the WebSocket library registers per call | 1.5–2 KiB | `context.WithCancel`, `AfterFunc`, `propagateCancel` |
| The WebSocket connection | 1.5 KiB | `websocket.newConn` |
| Two tickers and a timer | 1.1 KiB | `time.NewTicker`, `time.newTimer` |
| The peer itself, its maps and channels | about 1 KiB | `DB.run` |
| Three goroutine stacks (read loop, write loop, keep-alive) | about 16.6 KiB | Go memory minus live heap |

### CPU profile: write phase, 10,000 users

Share of relay CPU. Rows overlap where one function calls another.

| Share | What | Function |
|--:|---|---|
| 26.4% | System calls: 15.1% `read`, 11.1% `write` | `syscall.read`, `syscall.write` |
| 19.8% | Merge and store | `DB.applyFrom` |
| about 13% | Allocation and GC: 7.6% allocating (3.5% of it GC assists), 5.5% background marking | `runtime.mallocgc`, `gcAssistAlloc`, `gcBgMarkWorker` |
| about 15% | Goroutine scheduling and `select` | `runtime.mcall`, `schedule`, `selectgo` |
| 8.8% | Ack and pass on | `DB.putDone` (of which `DB.reply` 6.6%) |
| 5.6% | Decoding the frame | `readFrame` |
| 4.4% | Starting map iterations (about 1 µs per put) | `runtime.mapIterStart` |
| 4.2% | Registering and removing a context callback for every read and write | `context.AfterFunc` from `websocket.setupReadTimeout` and `setupWriteTimeout` |
| 3.3% | Locking and unlocking the per-soul merge locks, with no real contention | `sync.Mutex` in `applyFrom` |
| 2.7% | Encoding the ack | `DB.encode` |
| 1.7% | Listing upstream peers under the global peer lock, with none configured | `DB.upstream` |

### CPU profile: read phase, 10,000 users

| Share | What | Function |
|--:|---|---|
| 37.7% | Answering the get | `DB.handleGet` |
| 22.0% | System calls: 9.9% `read`, 12.1% `write` | |
| 18.0% | Encoding the reply | `DB.encode` |
| 11.0% | Checking each string for characters to escape, one byte at a time | `js.plain`, from `js.AppendQuote` |
| about 11% | Allocation and GC: 7.5% allocating (6.4% of it GC assists), 3.2% background marking | |
| 7.9% | Recording the subscription | `peer.want` |
| 6.3% | Copying the node out of the store | `memoryStore.Get` (clones two maps) |
| 5.1% | Context callbacks in the WebSocket library | as above |
| 2.5% | Decoding the frame | `readFrame` |

### CPU profile: fan-out phase, 10,000 subscribers

| Share | What | Function |
|--:|---|---|
| 84% | The subscribers' write loops | `peer.writeLoop` |
| 47% | One `write` system call per delivery | `syscall.write` |
| 22.5% | `select` in the write loop | `runtime.selectgo` |
| 9.3% | Queueing the message for 10,000 peers | `peer.send`, from `DB.putDone` |
| 3.2% | Arming the send timer per frame | `time.(*Timer).Reset` |

### Micro-benchmarks behind the proposals

| Question | Measurement | Result |
|---|---|---|
| How much of decoding is tokenizing? | One 259-byte put: `jsontext` reading every token, against `readFrame` | 355 ns of 1,186 ns (30%). The rest builds strings, maps and nodes: 33 allocations. |
| What is the floor for a scanner? | `json.Valid`; a loop that only looks at each byte | 226 ns; 108 ns |
| What does waking the writer cost? | `BenchmarkHandlePut` with and without waking the peer's write loop | 4.4 µs against 3.3 µs on Linux (25%) |
| What does fan-out cost before the socket? | `BenchmarkFanout`, 1,000 subscribers | 77 µs on Linux (215 µs on macOS), 1,064 allocations |
| What does a signature cost? | `BenchmarkCheckSEA`, 10 signed fields, `GOMAXPROCS=1` | 36.8 µs per field: 65% in `ecdsa.Verify`, 35% in JSON and allocation (44 allocations per field) |
| What does the GC cost with a large store? | 2,000,000 nodes of 4 fields in memory (1.55 GB live) | 1.45 s of CPU per GC cycle. A put takes 4.66 µs instead of 4.01 µs, with 15 idle cores absorbing the marking. On a busy relay that marking competes with the work. |
| Is JSON v2 faster? | See [N1](#n1-switching-to-encodingjsonv2-wholesale) | Same with v1 behavior; 15% with v2 behavior; 2.1× for `toTree` |
| How large is the dedup table? | Heap profile during the write phase on macOS, about 48,000 puts/s | 32.8 MB, and it grows in proportion to messages per second |

## How to work on an item

Follow the method [report.md](report.md) used:

1. **Benchmark first.** If no benchmark covers the item, add one in its own commit before changing anything, so the baseline includes it.
2. **One item per commit**, with the tests that cover its behavior. Follow the repository's commit style: a short imperative sentence, such as "Shard the message ID table".
3. **Measure before and after** on the same machine: 6 or more runs each, compared with `benchstat`. For anything touching the socket path, also run the load test on Linux and compare CPU per operation.
4. **Keep GUN.js compatibility.** Run `go test ./...` and the interop tests in [interop](interop/interop_test.go). The wire format must not change.
5. **Keep the portable path.** The core builds for `js/wasm` (see `storage/idbstore`) and for macOS and Windows. Anything Linux-only goes behind build tags in its own package.
6. **Record the result** in `report.md`, including items that did not help.

Each item below gives: where the code is, the evidence, what to change, the risks, and how to verify it.

## Tier 1: easy wins

Each is a few hours to a day. E1 to E7 are independent and can be done in any order.

### E1. Stop registering a context callback on every read and write

- **Where:** `peer.readLoop` and `peer.writeLoop` in [peer.go](peer.go); `Conn.Recv`, `Conn.Send` and `Conn.Close` in [transport/ws/ws.go](transport/ws/ws.go).
- **Evidence:** `github.com/coder/websocket` calls `context.AfterFunc(ctx, ...)` at the start of every `Reader` and `Write`, and stops it at the end. With a cancellable context that allocates, locks the parent context and edits its map of children, twice per message. It is 4.2% of write CPU and 5.1% of read CPU, and the pending registration of each blocked reader is part of the 1.5–2 KiB of context memory per connection.
- **Change:**
  1. Pass `context.Background()` to `conn.Recv` and `conn.Send`. `AfterFunc` on a context that can never be cancelled still allocates one small object, but it never touches a parent context: no shared lock, no map of children.
  2. Make closing the peer the only way to interrupt a read or write. In `DB.run`, replace `context.AfterFunc(rules, cancel)` with `context.AfterFunc(rules, p.close)`, registered once the peer exists. `DB.Close` already closes every peer. In `writeLoop`, replace the cancelling timer with `time.AfterFunc(sendTimeout, p.close)` and drop the extra context.
  3. Make `peer.close` close hard. `websocket.Conn.Close` performs the closing handshake and can wait 5 seconds; `CloseNow` does not. Add an optional interface next to `transport.Pinger`:

     ```go
     // Aborter is implemented by a Conn that can drop the connection at
     // once, without a closing handshake.
     type Aborter interface{ Abort() error }
     ```

     Implement it in `ws.Conn` with `c.ws.CloseNow()`, and have `peer.close` prefer it.
  4. State the contract in [transport/transport.go](transport/transport.go): `Close` (and `Abort`) must unblock a pending `Recv` and `Send`. `fakeConn` in `peer_test.go` already behaves that way.
- **Risk:** a transport that only honored the context would hang on close. Add a test that closes a peer blocked in `Recv` and one blocked in `Send`, for `ws.Conn` and the test connections.
- **Verify:** `context.AfterFunc` disappears from the load test CPU profile except for `runtime.newobject`. Prototype, together with E2, E3, E5 and E6: CPU per read 22.5 → 20.1 µs (−10%), CPU per write 22.6 → 21.5 µs (−5%), live heap per idle connection 17.9 → 17.2 KiB.

### E2. Keep the peer's queue array between batches

- **Where:** `peer.send`, `peer.next` and `peer.writeLoop` in [peer.go](peer.go).
- **Evidence:** `next` sets `p.out = nil` when the queue drains, so the next `send` allocates a new slice. A broadcast to 1,000 idle subscribers allocates 1,000 slices: `BenchmarkFanout` shows 1,064 allocations and 38 KB per update.
- **Change:** when `writeLoop` has sent a batch, hand its array back to the queue if the queue is still empty and the array is small (up to 256 slots). Clear the slots first so sent messages can be collected. Drop the spare array on the heartbeat tick if the queue is empty, so an idle peer still holds no queue memory. Code in [Appendix B](#appendix-b-prototype-code).
- **Risk:** `TestPeerQueueOrderAndBatches` asserts that a drained queue holds no slots. Change it to assert that after an idle heartbeat.
- **Verify:** prototype: `BenchmarkFanout` 1,064 → 51 allocations per update, 38 KB → 13 KB. The time does not change (it is the wake-ups; see M4 and M5). The gain is less garbage on busy relays.

### E3. Do not lock every recipient to read a PID that is not needed

- **Where:** `DB.putDone` and `DB.relayGet` in [dispatch.go](dispatch.go).
- **Evidence:** `!m.sentTo(q.getPID())` takes `q.mu` for every recipient of every message, and `sentTo` returns false at once when the message has no `"><"` hint, which is the usual case.
- **Change:** `if q != p && (m.Sent == "" || !m.sentTo(q.getPID()))`.
- **Verify:** `peer.getPID` leaves the fan-out profile. Part of the E1 prototype numbers.

### E4. Scan strings eight bytes at a time

- **Where:** `plain` and `AppendQuote` in [internal/js/js.go](internal/js/js.go).
- **Evidence:** `js.plain` is 11.0% of relay CPU in the read phase: it checks every byte of every string for a quote, a backslash, a control character or a non-ASCII byte before copying it.
- **Change:** process eight bytes per step with the classic "has a byte less than n" and "has a zero byte" tricks on a `uint64`, and keep the byte loop for strings shorter than 8 bytes. Code and its fuzz test are in [Appendix B](#appendix-b-prototype-code). No assembly, no build tags, no experiment flag.
- **Risk:** low. The prototype was fuzzed against the current function on 1.3 million inputs without a difference.
- **Verify:** prototype micro-benchmark: 100-byte string 53 → 13 ns, 24-byte soul 13 → 3.5 ns, 1 KB 500 → 111 ns (1.9 → 9 GB/s). A 5-byte key is slightly slower (3.5 → 4.2 ns) without the short-string guard. The micro-benchmark predicts less than the 11% the profile shows, because the profile also charges `plain` for loading cold strings into the cache. Expect 2–8% of read CPU; confirm with the load test profile.

### E5. Encode without key lists, into a pooled buffer

- **Where:** `keysOf`, `Node.appendJSON` and `graph.appendJSON` in [wire_encode.go](wire_encode.go); `DB.encode` in [dispatch.go](dispatch.go).
- **Evidence:** every encoded node builds a `[]string` of its keys even when the order does not matter, and `appendWire(nil)` grows its buffer from nothing. Encoding the benchmark put: 545 ns and 9 allocations; into a reused buffer and copied once at the exact size: 408 ns and 3 allocations.
- **Change:**
  1. In the unsorted path, range over the map directly: once for the states, once for the values. The two passes may visit fields in different orders, which is fine: JSON object order means nothing to GUN.
  2. In `DB.encode`, append into a buffer from a `sync.Pool`, then return `bytes.Clone` of it. Do not pool buffers larger than 64 KiB.
- **Risk:** the sorted path (`MarshalJSON`, used by tests comparing with `encoding/json`) must keep using sorted keys. `replyChunks` needs its key list and keeps it.
- **Verify:** `BenchmarkExpEncodeWire` in Appendix A; `DB.encode` in the read profile (18%).

### E6. Allocate less while decoding

- **Where:** `Node.UnmarshalJSONFrom`, `nodeMeta.readStates`, `readLink` in [graph.go](graph.go); `readMessage`, `readGraph` in [message.go](message.go).
- **Evidence:** decoding the benchmark put makes 33 allocations. A third are `Token.String()` for object names, and each field name is allocated twice (once under `">"`, once as the field). The states are read into one map and then copied into another.
- **Change, in two commits:**
  1. **Reuse the states map.** When `">"` holds exactly the node's fields, which is the normal case, use `meta.States` as `Node.States` instead of copying it. Trivial and safe.
  2. **Intern names and souls.** Read names with `dec.ReadValue()`, which returns the raw bytes without allocating, and look them up in a small direct-mapped table (for example 1,024 slots, indexed by `maphash.Bytes`). Field names and souls repeat from message to message, so most lookups hit. Rules:
     - Keep one table per pooled decoder (pool a small struct holding the decoder and the table). A global table is a data race.
     - Use the fast path only for names without a backslash, at most 64 bytes, that are valid UTF-8. Otherwise decode as now, so behavior with escapes and invalid UTF-8 does not change.
     - Skip interning for nodes with many fields. With 1,000 distinct field names the table thrashes: the prototype made `BenchmarkHandlePutLargeNode` 10% slower. Interning the first 16 names of a node, or disabling it after a run of misses, avoids that.
- **Risk:** `TestReadFrameMatchesV1` and the frame fuzz test must still pass; they compare against the old decoder.
- **Verify:** prototype: `ReadFrame/single` 33 → 18 allocations, 1,649 → 1,304 B; `HandlePut` 57 → 39 allocations (−32%), −4% time. The gain is mostly memory: stored field names share one string.

### E7. Give each merge lock its own cache line

- **Where:** `mergeMu [256]sync.Mutex` in [gun.go](gun.go).
- **Evidence:** a `sync.Mutex` is 8 bytes, so eight merge locks share one cache line. Cores that lock different souls still fight over the line. Locking and unlocking in `applyFrom` is 3.3% of write CPU, in a test where no two users write the same node. The dedup shards are already padded for this reason.
- **Change:** `mergeMu [256]struct { sync.Mutex; _ [56]byte }`.
- **Verify:** a new `BenchmarkHandlePutParallel` (see [benchmarks to add](#benchmarks-to-add)) at `-cpu 1,4,8,16`, and the lock share in the write profile.

### E8. Set the GC for a server

- **Where:** `gundb server` in [cmd/gundb/internal/cli/server.go](cmd/gundb/internal/cli/server.go); a section in GUIDE.md.
- **Evidence:** allocation and GC are 11–13% of relay CPU with the default `GOGC=100`, even with almost nothing in the heap. With a large in-memory store each cycle marks the whole store (1.45 s of CPU for 1.55 GB).
- **Change:**
  1. Add `--memory-limit` to `gundb server`, which calls `debug.SetMemoryLimit`. Default it to about 80% of the container's memory limit when one is set (read the cgroup limit).
  2. Document running with `GOGC=200` to `400` under that limit: the GC then runs a half to a quarter as often while memory is free, and tightens as the limit approaches.
- **Risk:** without a memory limit, a higher `GOGC` can run the machine out of memory. Only raise it together with the limit.
- **Verify:** `/gc/cpu/fraction` style metrics from `runtime/metrics`, and CPU per operation in the load test with a pre-loaded store.

### E9. Never block a writer on a slow subscriber

- **Where:** `peer.send` in [peer.go](peer.go); its callers `DB.putDone`, `DB.sendOwn`, `DB.relayGet`, `DB.offer`.
- **Evidence:** by reading the code, not by measurement. When a peer's queue is full (4,096 messages), `send` blocks the caller for up to 5 seconds before dropping the peer. The caller is the read loop of whoever wrote, and it serves its recipients one after another. A room with 100 stalled subscribers can stall the writer's connection for minutes. The queue is also bounded by count only, so 4,096 large messages per slow peer are allowed.
- **Change:** for messages fanned out to other peers, never wait. If the queue is full, record when it became full and return; a peer whose queue has been full for `slowPeer` is closed by the sweeper (see [the peer sweeper](#the-peer-sweeper)) or on the next `send`. Bound the queue by bytes as well, for example 4 MiB. Keep the blocking behavior only for a peer's own replies on its own read loop, where waiting is correct backpressure.
- **Risk:** behavior change for slow peers: they are dropped at the same deadline as today, but writers no longer wait for it. Cover with a test where one of many subscribers never reads.
- **Verify:** stress scenario S7 (slow consumers): the writer's p99 must not change when 1% of subscribers stall.

### E10. Do not start a goroutine per link on reads that need no network

- **Where:** `reader.objectJSON` and `fetchRefs` in [codec.go](codec.go); `DB.syncKey` in [operations.go](operations.go).
- **Evidence:** `Once` starts one goroutine per linked child to ask peers for it, even when that node was already asked for and the call returns at once. The profile of `BenchmarkOnceLocal` is dominated by goroutine wake-ups.
- **Change:** add a non-blocking `db.synced(soul) bool` that checks, under `interestMu`, whether the interest exists and its `done` channel is closed (and stamps `used`). In `objectJSON`, start a goroutine only for children where it returns false.
- **Scope:** this is the embedded client path (`Ref.Once`, `Ref.Put`), not the relay.
- **Verify:** `BenchmarkOnceLocal`, `BenchmarkUserOnce`.

### E11. Decode `toTree`'s JSON with v2

- **Where:** `toTree` in [codec.go](codec.go).
- **Evidence:** for a struct of 8 fields, `json.Marshal` plus `json.Decoder` with `UseNumber` takes 3.78 µs and 69 allocations. Most of it is the decode. `jsonv2.Unmarshal` into `any` is much cheaper: the v2 round trip takes 1.77 µs and 36 allocations.
- **Change:** keep `encoding/json.Marshal` for encoding, so tags, `omitempty` and custom marshalers behave exactly as today. Decode its output with `encoding/json/v2`:

  ```go
  var out any
  err := jsonv2.Unmarshal(b, &out, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
  ```

  Numbers arrive as `float64` instead of `json.Number`; `leaf` already accepts both and converts `json.Number` with the same parser.
- **Risk:** check the tests for large integers and for values with custom `MarshalJSON`. Do not switch the `Marshal` call or the user-facing `Unmarshal` in `Once` and `On` to v2 behavior; see N1.
- **Scope:** embedded client writes (`Put`, `Set`).
- **Verify:** `BenchmarkPutLocal`, `BenchmarkSet`, `BenchmarkUserPut`.

### E12. Trim the non-crypto cost of verifying a signature

- **Where:** `splitField`, `VerifyField`, `verify` in [sea/sea.go](sea/sea.go); `Restringify` in [internal/js/stringify.go](internal/js/stringify.go).
- **Evidence:** a signed field costs 36.8 µs to verify. `ecdsa.Verify` is 65% of it. The other 13 µs and 44 allocations are `json.Unmarshal` into a struct, `Restringify` (which uses the v1 token API and boxes every token), base64, `big.Int` conversion and string building. Signed writes cost 9 times an unsigned put, so on a network with SEA users this is the main CPU cost.
- **Change:**
  1. Fast path in `splitField` for the exact form SEA writes, `{":":value,"~":"signature"}`, as `signedValue` in [seacheck.go](seacheck.go) already does for reads. If the value is already in canonical form (a plain string, `true`, `false`, `null`, or a number that formats back to the same text), skip `Restringify`.
  2. Rewrite `Restringify` on `jsontext.Decoder`, writing straight into the output buffer and tracking key order without building a tree.
  3. Build the payload with appends into one buffer instead of string concatenation.
- **Risk:** signatures must match GUN.js byte for byte. The interop tests in [sea/interop_test.go](sea/interop_test.go) and the test vectors cover it; add a fuzz test comparing the new `Restringify` with the old one.
- **Verify:** `BenchmarkCheckSEA` with `GOMAXPROCS=1`. The ceiling is −35%; expect −15 to −20%.

## Tier 2: medium

Each is several days and touches more than one file.

### The peer sweeper

Several items below need the same building block, so build it first: **one goroutine per DB that visits peers on a schedule**, instead of timers and goroutines per peer. Keep peers in buckets by second (a timing wheel). On each tick it handles the peers of that bucket:

- sends the heartbeat if nothing was sent for a heartbeat interval;
- pings the peer if nothing was received from it (in a short-lived goroutine, since `Ping` blocks until the pong);
- closes the peer if a write has been in progress longer than `sendTimeout`, or its queue has been full longer than `slowPeer`.

Peers record `lastRecv`, `lastSend`, `writeStart` and `fullSince` as atomic timestamps.

### M1. Remove the global locks from the hot path

- **Where:** `memoryStore.mu` in [gun_store_default.go](gun_store_default.go); `DB.subsMu` and `DB.peersMu` in [gun.go](gun.go); `DB.recipients`, `DB.upstream`, `peer.want` in [peer.go](peer.go).
- **Evidence:** every put takes the store's single write lock, the single subscription lock (`recipients`) and the single peer lock (`upstream`, 1.7% of write CPU with no upstream peer at all). Every first get of a node takes the subscription lock. On 8 cores these cost a few percent; they are what stops the relay from scaling to 32 or 64 cores.
- **Change:**
  1. **Store:** split `memoryStore` into 256 shards by the same hash as the merge locks, each with its own lock and map. The soul index keeps its own lock.
  2. **Subscriptions:** split `db.subs` into 64 shards by soul hash.
  3. **Upstream peers:** keep the list of live dialled peers per direction in an `atomic.Pointer[[]*peer]`, rebuilt under `peersMu` when a peer connects or leaves. `upstream` then reads it without a lock.
- **Risk:** lock order. Document it: merge lock, then store shard, then index. `Scan` and `ListSouls` must take shards one at a time.
- **Verify:** parallel benchmarks at `-cpu 1,4,8,16,32`, and the mutex profile (`-mutexprofile`).

### M2. A dedup table without pointers

- **Where:** [dedup.go](dedup.go).
- **Evidence:** the table held 32.8 MB at about 48,000 puts per second, and it grows in proportion to the message rate: every message ID received, and every reply ID created, is kept for 9 to 18 seconds. At 500,000 messages per second that is several hundred MB. Each entry holds a `*peer`, so the GC scans the whole table on every cycle. `time.Now` for each entry is 2% of write CPU.
- **Change:**
  1. Replace `via *peer` with a 32-bit handle: an index into a table of live peers, plus a generation so that a reused index is not mistaken for the old peer. Store the time as 32-bit milliseconds since the table's start, compared with wrapping subtraction since it wraps after 49 days. An entry becomes `{at uint32; via uint32}`: 8 bytes, no pointers. The Go runtime does not scan a map whose keys and values hold no pointers.
  2. Read the time from a coarse clock: one atomic value updated every 50 ms by the sweeper. The TTL is 9 seconds, so that precision is enough.
  3. Optional, measure first: do not track the IDs of acks and replies sent to peers that connected to us. They are tracked only so that we would drop them if they came back, and an ack is routed toward whoever sent the request, never back to the peer that answered. That halves the entries. It needs a careful argument for meshes; keep it out of the first commit.
- **Verify:** `BenchmarkDupTrack`, `BenchmarkDupTrackParallel`, a new benchmark that reports bytes per tracked ID, and the GC CPU share in the load test.

### M3. Answer gets straight from the store

- **Where:** `DB.handleGet`, `DB.replyChunks` in [dispatch.go](dispatch.go); [gun_store_default.go](gun_store_default.go); `Store.Get` in [storage/pebblestore/pebblestore.go](storage/pebblestore/pebblestore.go).
- **Evidence:** a get clones the node's two maps out of the store (6.3% of read CPU), filters them, then encodes them (18%). With Pebble it is worse: `Get` builds maps and boxes every value only for the encoder to write them out again.
- **Change:** add an optional store interface, in the style of `FieldReader`:

  ```go
  // NodeEncoder is implemented by stores that can write a node's wire
  // form without building it. keep, if not nil, selects the fields.
  type NodeEncoder interface {
      AppendNode(ctx context.Context, dst []byte, soul string, keep func(field string) bool) (out []byte, fields int, err error)
  }
  ```

  The memory store encodes under its read lock. Pebble encodes straight from its iterator. `handleGet` uses it when the node has at most `nodeChunk` fields, passing a `keep` that combines the query's field match and `CanRead`. Larger nodes keep the chunked path.
- **Later, if reads dominate:** cache the encoded form of hot nodes (bounded, for example 64 MB), dropped when the node is written. A reply is then one copy.
- **Risk:** signed values and field filters must behave as now; the existing get tests cover them.
- **Verify:** `BenchmarkGetFieldLargeNode`, a new `BenchmarkGetNode` for whole small nodes on both stores, and the read phase of the load test. Expect −15 to −20% CPU per get on the memory store, more on Pebble.

### M4. Send a peer's own replies from its read loop

- **Where:** `peer.readLoop`, `peer.writeLoop`, `peer.send` in [peer.go](peer.go); `DB.reply` in [dispatch.go](dispatch.go).
- **Evidence:** every ack wakes the peer's write loop on another goroutine, usually on another thread: 25% of the put path in the benchmark, and a large part of the 15% scheduling share in the load test. A frame of several puts may also send its first ack alone before the rest are batched.
- **Change:**
  1. Add a mutex held while a frame is being written to the connection.
  2. Queue a reply to the peer that is being read without waking the write loop.
  3. After handling a whole frame (after `db.flush`), the read loop tries the mutex. If it gets it, it drains the queue and writes the batch itself. If not, the write loop is busy, so it signals `outWake` as today.
  4. The write loop takes the same mutex around its sends, so order is preserved.
  5. The send timeout comes from the sweeper (`writeStart`), not a timer per frame.
- **Risk:** a read loop blocked in a write stops reading that peer. That is correct backpressure for the peer's own replies, and the timeout bounds it. Messages from other peers still go through the write loop.
- **Verify:** `BenchmarkHandlePut`; CPU per write and p99 in the load test. Expect −10 to −15% CPU per write.

### M5. Coalesce frames for fan-out

- **Where:** `peer.writeLoop` in [peer.go](peer.go); a new option in [gun.go](gun.go).
- **Evidence:** a delivery costs 11 µs of relay CPU, 47% of it one `write` system call per message per subscriber. The write loop already batches what has piled up, but with a responsive peer nothing piles up.
- **Change:** add `Options.FlushDelay` (default 0, today's behavior). When set, a write loop that wakes waits until the oldest queued message is that old, or the queue reaches `maxBatch`, then sends one frame. At 100 updates per second per room and a 5 ms delay, frames carry several updates and system calls fall in proportion. Expose it as `gundb server --flush-delay`.
- **Follow-up, conflation:** when two queued messages for one peer write the same soul and field, the older one loses HAM at the receiver anyway. Dropping it under backpressure bounds the queue for fast-changing data such as cursors and presence. Do it only for a peer whose queue is past a threshold.
- **Risk:** adds up to the delay to delivery latency; that is the trade.
- **Verify:** fan-out scenarios S4 and S5 with several updates per second per room: system calls per delivered update, CPU per delivery, p99.

### M6. One goroutine per idle connection instead of three

- **Where:** `DB.run`, `peer.keepAlive`, `peer.writeLoop` in [peer.go](peer.go).
- **Evidence:** three goroutines, two tickers and a timer per connection: about 16.6 KiB of stacks and 1–2 KiB of timers and contexts.
- **Change, using the sweeper:**
  1. Remove `keepAlive`. The sweeper pings peers that sent nothing for a heartbeat interval. A peer that sends data has proved it is alive and needs no ping.
  2. Remove the heartbeat ticker from `writeLoop`; the sweeper queues the heartbeat.
  3. Start the write loop on demand: `send` starts it when the queue goes from empty to non-empty and no loop is running, and it exits when the queue is empty. With M4 many peers never need it.
- **Risk:** the on-demand loop must not lose a wake-up between "queue is empty, exiting" and a concurrent `send`; decide under `outMu`. The presence tests (a vanished peer is noticed in about 40 seconds) must still pass.
- **Verify:** goroutines per user and Go memory per user in the load test's idle line. Target: 1 goroutine and about 24 KiB per idle connection.

### M7. Bound and shrink subscriptions

- **Where:** `peer.want`, `DB.unsubscribe`, `DB.recipients` in [peer.go](peer.go).
- **Evidence:** every get subscribes the peer to the node until it disconnects. Each pair of peer and soul costs an entry in `p.wants` and one in `db.subs[soul]`, with a map per soul: roughly 100–150 bytes. A client that browses 10,000 nodes holds 10,000 subscriptions; a million clients with 100 each is 10–15 GB. Nothing bounds it, so it is also a way to exhaust the relay. `peer.want` is 7.9% of read CPU.
- **Change:**
  1. In `want`, return early when the soul is already known, before writing to the map.
  2. Add `Options.MaxSubscriptions` per peer (for example 10,000). Past it, drop the peer's least recently asked subscription. A dropped soul is subscribed again the next time the client asks for it.
  3. Store subscribers compactly: a small slice per soul while there are few (up to 8), a map beyond that. Most souls have one or two subscribers.
- **Risk:** item 2 changes behavior: a client stops getting live updates for nodes it asked for long ago. Make it an option and document it.
- **Verify:** stress scenario S10 (soak) for growth; a benchmark reporting bytes per subscription.

### M8. Trust signatures a cluster peer already verified

- **Where:** `DB.applyFrom` in [operations.go](operations.go); `DB.handleAck` in [dispatch.go](dispatch.go); peer modes in [peermode.go](peermode.go).
- **Evidence:** 36.8 µs per signed field, paid again by every relay a write passes through.
- **Change:**
  1. A per-peer flag for dialled peers, for example `?gundb_trust=verified` in the peer URL: signed data arriving from that peer skips signature verification (pass `allChecked`). It applies only to peers this DB dials, never to peers that connect to it.
  2. Verify inline when a message has one or two signed fields, and take a slot from a shared semaphore of `GOMAXPROCS` for more, instead of starting up to `GOMAXPROCS` goroutines per message. Under load, many messages each starting 16 goroutines oversubscribe the CPUs.
- **Risk:** a security trade. A compromised or misconfigured upstream relay can inject forged user data into every relay that trusts it. Off by default, documented with that warning, and only for relays under one operator.
- **Verify:** `BenchmarkHandlePutSigned` through a trusted peer; stress scenario S6.

### M9. Use more than one core for one busy connection

- **Where:** `peer.readLoop` in [peer.go](peer.go); `DB.dialLoop` in [gun.go](gun.go).
- **Evidence:** one connection is read, decoded and merged by one goroutine. That is right for a client. For a link between two relays, which carries everything the cluster writes, it caps replication at one core: about 250,000 unsigned puts per second, or about 27,000 signed fields per second.
- **Change, simplest first:**
  1. **Several connections per upstream peer** (`?gundb_conns=4`). Send each message on the connection chosen by the hash of its first soul. HAM merges are commutative and idempotent, so order across connections does not matter. Each connection gets its own read loop on the far side.
  2. **Or a pipeline per connection:** the read loop decodes and hands each message to one of N workers chosen by soul hash, which keeps order per soul. Acks need care, so prefer option 1.
- **Verify:** stress scenario S9 (relay mesh): replication lag and throughput against the number of connections.

## Tier 3: hard, high payoff

Each is weeks, with design work first.

### H1. An event-driven connection layer

- **Goal:** hold idle connections with no goroutine and no buffers: 2–4 KiB per connection instead of 34.5 KiB. One million clients then fit in about 4 GiB instead of 35 GiB. Fan-out writes go straight from a worker to the socket, with no goroutine to wake.
- **Why it is hard:** `transport.Conn` is pull-based (`Recv` blocks), and the core runs loops per peer. An event-driven transport pushes frames.
- **Stage 1, own the upgrade (medium, useful alone).** Accept TCP connections directly and perform the WebSocket upgrade without `net/http`, keeping one goroutine per connection. That removes the two 4 KiB buffers and the request kept alive for the connection's lifetime: about 10 KiB per connection. It also allows building a server frame once and writing the same bytes to every recipient, and with `Compress`, compressing once per broadcast instead of once per recipient (the library takes a 1.2 MB flate writer from a pool for every compressed message). Candidates to evaluate: `gobwas/ws` (low-level frames, upgrade without `net/http`), `lxzan/gws`. Check their maintenance and API when starting. `ServeHTTP` stays for users who mount the DB on their own mux; `gundb server` uses the new listener. Authentication moves from HTTP middleware to a callback that sees the upgrade request's headers and returns the connection's context.
- **Stage 2, readiness-driven I/O (hard).**
  1. Split `peer` from its loops: the core exposes `HandleFrame(peer, frame)` and asks the transport to write.
  2. A Linux-only package (build tag) registers sockets with epoll. A fixed pool of workers reads the frames that are ready, with at most one worker per connection at a time so order holds. Partial frames are kept per connection in a small pooled buffer.
  3. Writes try a non-blocking `write` at once; what does not fit is queued and finished when the socket becomes writable.
  4. TLS is terminated in front (the CLI already requires that).
  5. The goroutine transport remains the default and the only one on macOS, Windows and wasm, and for dialled peers.
- **When it is worth it:** when connections times 35 KiB is what limits a machine (beyond roughly 200,000 clients per node), or broadcast dominates. Do M6 and stage 1 first; together they roughly halve memory per connection at a fraction of the risk.
- **Verify:** stress scenarios S1 and S4 at 100,000 and 1,000,000 connections.

### H2. Nodes without maps on the hot path

- **Evidence:** a put allocates at least eight maps (decoded fields, states, the graph; two for the stored fields being compared; the changed graph and its node), and starting map iterations alone is 4.4% of write CPU. After E6, maps are most of what `HandlePut` still allocates. Each value is also boxed in the `Value` interface: an allocation per string, number and link.
- **Change:** an internal flat node for decode, merge and encode:

  ```go
  type wfield struct {
      name  string
      val   Value
      state float64
  }
  type wnode struct {
      soul   string
      fields []wfield // unsorted; nodes are small
  }
  ```

  A put's graph becomes a short slice of these. The public `Node` with its maps stays at the `Store` interface; the default memory store gets a native path so no conversion happens there. For large nodes (more than about 32 fields) build an index on demand.
- **Optional second step, breaking:** make `Value` a struct (`kind`, `num`, `str`) instead of an interface. It removes the boxing but changes the `Store` API, so it belongs in a major version.
- **Breadth:** `message.go`, `graph.go`, `operations.go`, `seacheck.go`, `auth.go` (per-peer views), `quota.go`, `wire_encode.go`.
- **Verify:** `BenchmarkHandlePut` allocations 39 → about 15; expect 20–30% less time on the put path.

### H3. An in-memory store the GC does not scan

- **Evidence:** 2,000,000 nodes in the default store are 1.55 GB of maps and boxed values, and every GC cycle spends 1.45 s of CPU walking them.
- **First, use what exists:** for a large dataset use `pebblestore`. Its block cache lives outside the Go heap when built with cgo (Pebble's `internal/manual` allocates with C `calloc`; without cgo it falls back to Go byte slices, which still hold no pointers).
- **If memory-only is required:** store each node as one byte slice (a sorted field table, states, values in the binary form `pebblestore` uses) in `map[string][]byte`, or go further with large slabs and `map[uint64]uint32` offsets, which holds no pointers at all. Reads decode on demand; M3's `NodeEncoder` makes gets a direct transcode.
- **When it is worth it:** relays that keep tens of millions of fields in memory.

### H4. Scale writes across relays

- **Evidence:** by design every relay sends every write to all the peers it dialled, so each relay in a cluster stores and verifies everything. Adding relays adds connection capacity, not write capacity.
- **Direction:** partition souls across relays (consistent hashing on the soul's first segment or on the user's public key), route gets and puts to the owner, replicate each partition to a few relays only. This is an architecture project, not a code optimization, and it changes what a relay is. Raise it when one relay's write capacity, after the items above, is the limit.

### H5. Batch socket writes with io_uring

- **Evidence:** in fan-out, 47% of CPU is one `write` per subscriber. io_uring can submit thousands of sends in one system call.
- **Status:** Go has no support in the standard library, the third-party packages are young, and it needs H1 stage 2 first. Revisit only if fan-out system calls still dominate after M5 and H1.

## Tier 4: not worth doing now

### N1. Switching to `encoding/json/v2` wholesale

- The wire path does not use reflection-based JSON at all: frames are read with `jsontext` and written by hand.
- In Go 1.27, `encoding/json` is implemented on the v2 engine. Measured on the struct `Once` decodes: v1 API 271 ns, v2 with `json.DefaultOptionsV1()` 271 ns, v2 with its own defaults 230 ns.
- The 15% comes only from v2's different behavior: field names match case-sensitively, nil maps and slices encode as `{}` and `[]`, duplicate names and invalid UTF-8 are errors, `omitempty` means something else. For `Put` a nil map would become an empty node instead of a deletion. Users would see their data change.
- `Marshal` alone: 867 → 770 ns. Not worth a behavior change.
- The one real gain is E11.

### N2. Arenas

- `arena` exists in Go 1.27 only under `GOEXPERIMENT=arenas`, with no compatibility promise and no plan to make it stable.
- An arena frees everything at once. Decoded strings and values are stored in the database, so they outlive the frame; a value that escapes a freed arena is a use-after-free.
- The measured prize is small: allocation and GC are 11–13% of relay CPU in total, and E2, E5, E6 and H2 remove most of the per-frame garbage safely.

### N3. SIMD

- The `simd` package is also an experiment (`GOEXPERIMENT=simd`); hand-written assembly would need amd64 and arm64 versions and their tests.
- Frames are small (200–300 bytes), where vector setup pays little. Tokenizing is 30% of decoding, and decoding is 2.5–5.6% of relay CPU: the ceiling is under 2%.
- The one loop that matters gets 4× from E4 in portable Go.
- What benefits from vector code already has it: WebSocket masking (assembly in `coder/websocket` for amd64 and arm64), SHA-256 and P-256 in the standard library.
- Revisit for bulk sync of very large frames, if a profile ever shows it.

### N4. Another JSON library (sonic, goccy/go-json, simdjson-go)

Same reasoning as N3, plus a dependency. Some are amd64-only or rely on runtime internals.

### N5. A hand-managed heap (cgo malloc, mmap, `GOGC=off`)

- Go pointers cannot live in C or mmap memory, so every structure would have to be rewritten around offsets anyway. That rewrite is M2 and H3, which get the benefit while staying in safe Go.
- `GOGC=off` without a memory limit ends in an out-of-memory kill. With `GOMEMLIMIT` it is E8.

### N6. Pooling client WebSocket connections

A client holds one long-lived connection; there is nothing to pool or reuse on the server. The useful forms of the idea are M6 and H1 (share per-connection resources) and M9 (several connections between two relays).

### N7. DNS caching or pooling

The relay resolves names only in `dialLoop`, for the few peers it dials, and only while one is down. Accepting clients involves no DNS. One related fix is worth making: replace the fixed 2-second redial with exponential backoff and jitter, so that Go clients do not all reconnect in step when a relay restarts.

### N8. Profile-guided optimization

Measured: the relay built with `-pgo` from its own load test profiles shows no difference within noise (177,000 puts/s at 4.0 cores both ways). The time is in system calls and the runtime, which PGO does not change. It is free to add later (`default.pgo` in `cmd/gundb`) once more of the time is in gundb's own code.

### N9. A hand-written JSON scanner in place of `jsontext`

The ceiling is about 200 ns of a 1,186 ns decode (17%), or under 1% of relay CPU, for a parser that must be fuzzed against the reference for every malformed input. Reconsider after H2, when maps are gone and tokenizing is what is left.

### N10. Strings that point into the frame (`unsafe.String`)

It saves the copy, but a stored 5-byte value would then keep its whole frame alive. E6's interning removes most of the same allocations without that.

### N11. Returning frames to the read pool without copying

`message.raw` and `getQuery.raw` point into the frame and are queued for other peers. Recycling the buffer under them corrupts data silently. The saving is one allocation and one copy per frame.

### N12. Lock-free maps

Sharding (M1) removes the contention with ordinary mutexes. `sync.Map` and lock-free tables cost more per operation and more memory.

### N13. HTTP/2, HTTP/3 or WebTransport

These would change how clients connect, not how fast the relay is, and GUN.js speaks WebSocket.

## Suggested order

| Phase | Items | Exit check |
|---|---|---|
| 0. Measure | The [stress test](#stress-test-plan) tooling and the [benchmarks to add](#benchmarks-to-add) | A baseline on Linux hardware, with the relay as the limit rather than the generator |
| 1. Quick wins | E1, E2, E3, E4, E5, E6, E7 | CPU per read −15%, CPU per write −8%, allocations per put −30% |
| 2. Safety under load | E9, M7 (bound), E8 | A stalled subscriber no longer delays a writer; memory is bounded under soak |
| 3. Scheduling and memory | The sweeper, M4, M6, M2 | 1 goroutine and about 24 KiB per idle connection; CPU per write −10% more |
| 4. Read and fan-out | M3, M5, M1 | CPU per get −15% more; system calls per fan-out update fall with `FlushDelay` |
| 5. Signed data and clusters | E12, M8, M9 | Signed puts per core up; replication no longer capped at one core |
| 6. Structural | H1 stage 1, then H2; H1 stage 2 only with a connection target that needs it | Decided on the numbers from phases 1–5 |

E10 and E11 help applications that embed gundb as a client; do them whenever that path matters.

The percentages are targets from prototypes and profiles, not promises. Re-profile after each phase: removing one cost changes the ranking of the rest.

## Stress test plan

### What the current load test cannot tell

[loadtest](loadtest/main.go) is a good start: it runs the relay in its own process, speaks the wire protocol like a browser, and reports memory per user. For a high-traffic network it has these limits:

- **The generator is the limit.** It shares the machine with the relay and saturates first.
- **Closed loop.** Users wait for each answer, so latency under overload is hidden.
- **One workload shape.** One node per user, unsigned data, no connection churn, one relay, a 10-second run.
- **Reads subscribe to everything**, which is not how clients behave and inflates memory.
- **macOS results mislead.** At 10,000 users macOS showed 48,000 puts/s where Linux showed 177,000 on the same hardware.

### Environment

- **Linux, on the hardware class of production.** Relay and generators on separate machines in one network. Two or more generator machines for every relay machine.
- **Pin and record.** Fix the relay's `GOMAXPROCS` and CPU set. Record Go version, commit, kernel, instance type, `GOGC` and `GOMEMLIMIT` with every result.
- **Kernel limits to raise before large runs:**

  | Setting | Why |
  |---|---|
  | `ulimit -n`, `fs.nr_open`, `fs.file-max` | one descriptor per connection |
  | `net.core.somaxconn`, `net.ipv4.tcp_max_syn_backlog` | reconnect storms |
  | `net.ipv4.ip_local_port_range`, several source addresses per generator | one address reaches one relay port from about 64,000 ports at most |
  | `net.ipv4.tcp_rmem`, `net.ipv4.tcp_wmem` (minimum and default) | kernel memory per idle socket |
  | `net.netfilter.nf_conntrack_max`, or no connection tracking | tables overflow at high connection counts |

- **A proxy in the path** for at least one run of each scenario, if production puts a TLS proxy in front.

### Changes to the load test tool

1. **Target an existing relay** (`-addr`), so generators run elsewhere. Keep the child-process mode for laptops.
2. **Open-loop load:** `-rate` operations per second in total, with arrival times fixed in advance. Measure latency from the time an operation was due, not from when it was sent.
3. **Scenarios as flags or a small config file**, each with its own mix (below).
4. **Signed writes:** create users and sign payloads before the timed phase, so the generator's CPU is not spent on ECDSA.
5. **Distributed runs:** each generator takes a range of user IDs and writes its results as JSON, including latency histograms that can be merged (HDR histogram or fixed buckets). A small command merges them.
6. **Relay metrics endpoint**, sampled every second by the tool: the values under [What to record](#what-to-record).
7. **Automatic profiles:** CPU, heap, goroutine, mutex and block profiles at fixed offsets in each phase, saved beside the results. Enable `runtime.SetMutexProfileFraction` and `SetBlockProfileRate` in the relay under a flag.
8. **A correctness check at the end** of every run: read back every node written and compare with the model the generator kept. A fast relay that loses writes has failed.
9. **A GUN.js client** in at least one scenario, to keep the test honest about the real client.

### Scenarios

| ID | Scenario | Shape | Question it answers |
|---|---|---|---|
| S1 | Idle connections | Ramp to 10k, 100k, 1M clients, then hold 10 minutes | Memory and goroutines per connection; heartbeat and ping CPU at rest |
| S2 | Writes | Open loop; step the rate up until p99 passes the target | Sustainable puts per second per core |
| S3 | Reads | Same, gets of existing nodes, with a hot set (for example 90% of reads to 10% of nodes) | Sustainable gets per second per core |
| S4 | Fan-out, one large room | 1 writer, 10k to 100k subscribers, 1 to 100 updates/s | Delivery latency and CPU per delivery |
| S5 | Fan-out, many rooms | 10,000 rooms of 10 to 100 members, each updated a few times per second | The usual chat shape; cost of the subscription index |
| S6 | Signed data | S2 and S5 with SEA users, 1 to 10 signed fields per put | Verification throughput; effect of E12 and M8 |
| S7 | Slow consumers | S4 with 1% of subscribers not reading, and 1% on a slow link | That writers and other subscribers are not delayed (E9) |
| S8 | Reconnect storm | Drop all clients at once; they reconnect with their interests | Accept rate, resubscribe cost, time until latency is normal again |
| S9 | Relay mesh | 3 relays peered; clients spread across them; writes on one, reads on another | Replication lag; the one-core limit (M9); duplicate suppression |
| S10 | Soak | The mixed workload S12 for 24 hours with client churn | Leaks: subscriptions, interests, dedup table, goroutines, descriptors |
| S11 | Abuse | Frames at the 64 MB limit, malformed JSON, floods of gets for missing nodes, a client subscribing to millions of souls | That limits hold and other clients keep their latency |
| S12 | Mixed | For example 90% idle clients, 9% readers and subscribers, 1% writers, 20% signed | The number to plan capacity with |
| S13 | Persistence | S2 and S3 on Pebble, synced and not, with a dataset larger than memory | Disk as the limit; compaction stalls; cache size |
| S14 | Faults | Kill and restart a relay; add latency and loss between relays (`tc netem`) | Recovery time; that no acknowledged write is lost |

### What to record

- **From the generators:** throughput; latency p50, p95, p99, p99.9 and maximum, from due time; errors and timeouts; for fan-out, deliveries missed and delivery latency; the result of the correctness check.
- **From the relay** (`runtime/metrics` and its own counters):

  | Metric | Why |
  |---|---|
  | CPU seconds, by user and system | CPU per operation, and how much is system calls |
  | Resident memory, live heap, heap goal | memory per connection; the GC's headroom |
  | GC CPU fraction, cycles per minute, pause times | the cost of the heap |
  | Bytes and objects allocated per second | to tie GC cost to operations |
  | Goroutines | per connection, and leaks |
  | Connected peers; accepts and closes per second | churn |
  | Total queued messages and bytes across peers; peers dropped as slow | backpressure |
  | Dedup table entries; subscriptions; interests; pending requests | growth of each table |
  | Messages in and out per second, by kind (put, get, ack) | to normalise everything else |

- **From the system:** context switches, system calls per second (`perf stat`), network bytes and retransmits, socket memory (`/proc/net/sockstat`), disk latency for S13.

### Procedure

1. **Define the targets first.** For example: p99 under 50 ms for writes and reads, p99 under 100 ms for fan-out delivery, no lost acknowledged write, memory per connection under a stated figure.
2. **Find the knee.** For each scenario raise the load in steps (each held for 2–5 minutes after a warm-up) until a target is missed. The last step that met every target is the scenario's capacity.
3. **Repeat three times** and report the median and the range. A difference smaller than the range between two runs of the same code is noise.
4. **Take profiles at 70–80% of capacity**, not at saturation, where queueing distorts them.
5. **Compare builds on the same machines on the same day.**
6. **Keep a results file per run** (`loadtest/results/<date>-<commit>-<scenario>.json`) and a table in `report.md`.
7. **Run a small version nightly or per pull request** (S2, S3, S4 at 1,000 users, 30 seconds each) and fail on a change of more than 10% in CPU per operation or memory per connection.

### Benchmarks to add

Micro-benchmarks stay the fast loop for single items. The current ones are single-threaded and use a fake connection, so add:

| Benchmark | Covers |
|---|---|
| `BenchmarkHandlePutParallel`, `BenchmarkHandleGetParallel` with `b.RunParallel`, many peers and souls, run at `-cpu 1,4,8,16` | E7, M1: scaling with cores |
| `BenchmarkGetNode` for a whole small node, on the memory store and on Pebble | M3 |
| `BenchmarkFanoutSockets`: 1,000 real loopback WebSockets | M4, M5, H1: the socket cost the fake connection hides |
| `BenchmarkIdlePeers`: reports bytes and goroutines per connected peer | M6, H1 |
| `BenchmarkDupMemory`: bytes per tracked ID | M2 |
| `BenchmarkSubscriptions`: bytes per subscription, and `want` for a peer with 10,000 souls | M7 |
| `BenchmarkHandlePutBigStore`: a put with 2,000,000 nodes loaded | E8, H3: GC cost with a large heap |
| `BenchmarkCheckSEA` at `-cpu 1` | E12, M8 |

## Appendix A: reproduce the measurements

Baseline load test and profiles, on Linux:

```sh
go build -o loadtest-bin ./loadtest
ulimit -n 200000
./loadtest-bin -users 1000,10000 -duration 6s

# In a second shell while a run is in a phase; the URL is printed per run:
curl -s "$RELAY/debug/pprof/profile?seconds=8" -o write.cpu
curl -s "$RELAY/debug/pprof/heap" -o idle.heap
go tool pprof -top -cum loadtest-bin write.cpu
go tool pprof -sample_index=inuse_space -top loadtest-bin idle.heap
```

From macOS, build for Linux and run in a container:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/lt/loadtest ./loadtest
docker run --rm --ulimit nofile=200000:200000 -v /tmp/lt:/w -w /w golang:1.25 \
  ./loadtest -users 10000 -duration 6s
```

Micro-benchmarks and the GC trace:

```sh
go test -run '^$' -bench 'ReadFrame|HandlePut$|Fanout/canRead=none|CheckSEA' -benchmem -count 6 .
GOMAXPROCS=1 go test -run '^$' -bench 'CheckSEA$' -benchmem .
GODEBUG=gctrace=1 go test -run '^$' -bench HandlePutBigStore -benchtime 300000x .
```

The experiment benchmarks used for this document (`BenchmarkExpOnceDecode`, `BenchmarkExpToTree`, `BenchmarkExpTokenizeOnly`, `BenchmarkExpEncodeWire`, `BenchmarkExpHandlePutNoWake`, `BenchmarkExpHandlePutBigStore`) are not in the repository. Each is a few lines:

- **v1 against v2:** `json.Unmarshal`, `jsonv2.Unmarshal`, and `jsonv2.Unmarshal` with `json.DefaultOptionsV1()` into the test struct `Member`; `toTree` against `jsonv2.Marshal` plus `jsonv2.Unmarshal` into `any`.
- **Tokenize only:** reset a `jsontext.Decoder` on `putFrame` and call `ReadToken` until `io.EOF`.
- **No wake:** `BenchmarkHandlePut` without starting `writeLoop`, with `outWake` filled beforehand, truncating `p.out` after each iteration.
- **Big store:** `BenchmarkHandlePut` after putting N nodes of 4 fields into the store.

## Appendix B: prototype code

These passed the existing tests in a scratch copy, except where noted. Treat them as starting points.

### E4: `plain`, eight bytes per step

```go
// plain reports whether s is valid UTF-8 with nothing to escape.
func plain(s string) bool {
	if len(s) < 8 {
		return plainBytes(s) // the current byte loop
	}
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
	)
	b := unsafe.Slice(unsafe.StringData(s), len(s))
	i := 0
	var high uint64 // OR of every word: its top bits say whether all is ASCII
	for ; i+8 <= len(b); i += 8 {
		w := binary.LittleEndian.Uint64(b[i:])
		ctl := (w - lo*0x20) &^ w // a byte below 0x20
		q := w ^ (lo * '"')
		quote := (q - lo) &^ q // a byte equal to '"'
		bs := w ^ (lo * '\\')
		back := (bs - lo) &^ bs // a byte equal to '\\'
		if (ctl|quote|back)&hi != 0 {
			// A byte of this word needs escaping. Returning false would do;
			// asking the byte loop is what was fuzzed.
			return plainBytes(s[i:]) && (high&hi == 0 || utf8.ValidString(s[:i]))
		}
		high |= w
	}
	ascii := high&hi == 0
	for ; i < len(b); i++ {
		c := b[i]
		if c < 0x20 || c == '"' || c == '\\' {
			return false
		}
		ascii = ascii && c < utf8.RuneSelf
	}
	return ascii || utf8.ValidString(s)
}
```

Test it with a fuzz target that compares it with the byte loop:

```go
func FuzzPlain(f *testing.F) {
	f.Add("hello")
	f.Fuzz(func(t *testing.T, s string) {
		if plain(s) != plainBytes(s) {
			t.Fatalf("%q", s)
		}
	})
}
```

### E2: keep the queue array

```go
// reuse gives the array of a sent batch back to the queue if it is empty.
func (p *peer) reuse(batch [][]byte) {
	if cap(batch) == 0 || cap(batch) > 256 {
		return
	}
	clear(batch) // let the sent messages go
	p.outMu.Lock()
	if p.out == nil {
		p.out = batch[:0]
	}
	p.outMu.Unlock()
}
```

In `next`, when the queue drains, return `p.out[:n]` (keeping its capacity) instead of `p.out[:n:n]`. In `writeLoop`, call `p.reuse(batch)` after `conn.Send` returns. On the heartbeat tick, set `p.out = nil` if it is empty. `TestPeerQueueOrderAndBatches` fails until it is changed to check for the empty queue after a heartbeat.

### E6: interning names while decoding

```go
// frameDecoder is what the pool holds: a decoder and its table of names.
type frameDecoder struct {
	dec   *jsontext.Decoder
	names [1024]string
}

var nameSeed = maphash.MakeSeed()

// name reads a string token, an object name or a string value, and
// returns a shared copy of it when it is short and needs no unescaping.
func (d *frameDecoder) name() (string, error) {
	v, err := d.dec.ReadValue()
	if err != nil {
		return "", err
	}
	if len(v) < 2 || v[0] != '"' {
		return "", errors.New("gundb: not a string")
	}
	body := v[1 : len(v)-1]
	if len(body) > 64 || bytes.IndexByte(body, '\\') >= 0 || !utf8.Valid(body) {
		out, err := jsontext.AppendUnquote(nil, v) // as Token.String does
		return string(out), err
	}
	slot := &d.names[maphash.Bytes(nameSeed, body)%uint64(len(d.names))]
	if *slot != string(body) { // compared without allocating
		*slot = string(body)
	}
	return *slot, nil
}
```

Use it for the keys in `readMessage`, the souls in `readGraph`, the field names in `Node.UnmarshalJSONFrom` and `nodeMeta.readStates`, the soul in `nodeMeta.read` and the soul in `readLink`. Check what `Token.String` returns for invalid UTF-8 under `AllowInvalidUTF8` and make the slow path match it exactly. Add the guard for nodes with many fields described in E6.

### E5: encode into a pooled buffer

```go
var encodeBufs = sync.Pool{New: func() any { b := make([]byte, 0, 1024); return &b }}

func (db *DB) encode(m *message) []byte {
	sp := encodeBufs.Get().(*[]byte)
	raw, err := m.appendWire((*sp)[:0])
	if err != nil {
		encodeBufs.Put(sp)
		db.log.Error("gundb: encode failed", "err", err)
		return nil
	}
	out := bytes.Clone(raw)
	if cap(raw) <= 1<<16 {
		*sp = raw
	}
	encodeBufs.Put(sp)
	return out
}
```
