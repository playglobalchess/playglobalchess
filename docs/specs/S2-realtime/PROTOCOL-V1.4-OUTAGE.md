# Protocol §4A v1.4 — outage abort, SERVER_BUSY and the pause notice (amendment + implementation slice)

| Field | Value |
|---|---|
| Spec ID | SPEC-S2-PROTOCOL-V1.4 (amends SPEC-S2-PROTOCOL §3.1, §4A, §5; implements ADR-20) |
| Owner | S2 Real-time + Architecture |
| Status | DRAFT (the owner decided ADR-20 on 2026-11-27; no other stream has recorded a review, so this is not RATIFIED) |
| Version | 0.1 |
| Last updated | 2026-11-30 |
| Implements (master IDs) | X-2, X-13, ADR-14, ADR-20, NFR-2, NFR-5, NFR-10 |
| Depends on | ADR-20 (`docs/MASTER-PLAN.md`); SPEC-S2-GAME-SERVER-GS9 (the server behaviour these frames carry); PROTOCOL.md at wire 1.3 |
| Gates it feeds | Re-runs the G-D freeze corpus. Required before GS-9 build step 5 (the switch). |

> **Why this document exists.** It is the exact contract text that will be folded
> into `PROTOCOL.md` when v1.4 is implemented, kept separate (as v1.1 to v1.3 were)
> so the frozen contract never describes behaviour the shipped codec does not
> have. The reasons and the scope boundary are in ADR-20. Server behaviour is in
> [GAME-SERVER-GS9-OUTAGE-CREDIT.md](GAME-SERVER-GS9-OUTAGE-CREDIT.md). This
> document pins only bytes, codes, tables and client rules.
>
> **Implemented in the codec, not yet in the server or web client.** The Rust
> codec, UniFFI, wasm, the Go seams, the web TypeScript mirror and the
> Swift and Kotlin parity suites carry sections 2 to 4, and the wire tables are
> folded into `PROTOCOL.md` (wire 1.4). The real store persists
> `GameEnded{ABORT_OUTAGE}`. Sections 5 (behaviour rows) and the amended client
> rule are not in `PROTOCOL.md` yet: they describe server and web behaviour that
> build steps 3 and 4 add, and they fold in with those changes.

## 1. Summary of changes

| Kind | Change | Additive? |
|---|---|---|
| Termination | `0x0B ABORT_OUTAGE` | yes |
| `MOVE_REJECTED.reason` | `0x07 SERVER_BUSY` | yes |
| `ERROR.code` | `0x07 SERVER_BUSY` | yes |
| Server message | `0x8B SERVICE_STATUS {paused: bool, since_ms: u64}` | yes |
| Client rule | one exemption to "never resend a `MOVE`" | rule change |

Major `ver` stays `0x01`. No existing wire code moves. No frame body changes.
**One Rust and Go enum index does move:** `SERVICE_STATUS` is declared before
`Error` (section 2), so `Error`'s serde variant index goes from 10 to 11. Its
wire type code stays `0x8F`, so no byte on the wire changes for it.

## 2. §4A.2 message type codes (row added)

| Code | Dir | Message |
|---|---|---|
| 0x8B | S | SERVICE_STATUS |

Rust `ServerMsg` and the Go `ServerMsgType` seam: `ServiceStatus` goes after
`DrawDeclined` and before `Error` (`protocol/codec/src/message.rs:130-132`,
`services/game-server/internal/codec/message_seam.go:147-148`). In Go,
`SMDrawDeclined` stays 9, `SMServiceStatus` is 10 and `SMError` becomes 11. The
seam test and its corpus map gain the new code, and the coverage guard is bumped.

## 3. §4A.3 payload layout (row added)

```
SERVICE_STATUS   paused:bool, since_ms:u64
```

- `paused` is encoded like `SEEK.rated`: one byte, `0x00` or `0x01`. Any other
  value is malformed.
- `since_ms` is the epoch millisecond of the last committed renewal when
  `paused` is true, and `0` when `paused` is false. **Decode invariant:**
  `paused == false` requires `since_ms == 0`. A frame that violates it is
  malformed on encode and decode. (GS-9 section 7 does not give the false value;
  this slice pins it as `0`, which is the only value the server has no use for.)
- It carries no `game_id`. It is about the cluster, not one game.

## 4. §4A.4, §4A.5, §4A.7 enums (rows added)

| Enum | New value |
|---|---|
| §4A.4 `reason` (MOVE_REJECTED) | `0x07 SERVER_BUSY` |
| §4A.5 `termination` (GAME_END, STATE) | `0x0B ABORT_OUTAGE` |
| §4A.7 `error code` (ERROR) | `0x07 SERVER_BUSY` |

Meaning:
- `SERVER_BUSY` (both): the server could not decide the command because it has no
  fresh proof that the cluster was serving. **The command was not applied**, and
  nothing was written. It is returned only for a command that would otherwise have
  been applied; a duplicate re-ack and every cheap reject get their normal reply
  (GS-9 section 6).
- `ABORT_OUTAGE`: a long service outage voided the game. The result vector is all
  draws and the game is unrated, as for `ABORT`. It applies in `GAME_END`, in the
  `STATE` body (`termination` when `status == ENDED`) and in the persisted
  `GameEnded` event (§4A.8), which is why the event codec must accept it too.

The decode-time invariants of §4A.6 are unchanged. `termination != 0x00` iff
`status == ENDED` now allows `0x0B`.

`0x0B` is also the value `protocol/codec/tests/negative.rs:766` uses as its
"unknown termination", so that vector moves to `0x0C`.

## 5. §5 edge cases (rows replaced or added)

| Case | Contract behavior |
|---|---|
| **MOVE or TAKEBACK_ACCEPT with no proof** (new) | `MOVE_REJECTED{reason=SERVER_BUSY, ply_expected=current ply}` for a `MOVE`; `ERROR{code=SERVER_BUSY}` for a `TAKEBACK_ACCEPT`. Not applied. |
| **SEEK with no proof** (new) | `ERROR{code=SERVER_BUSY}`, before any pool lookup. |
| **Pause notice** (new) | On a pause the server sends `SERVICE_STATUS{paused: true, since_ms}` to every authenticated connection once. On restoration, in this order: a `STATE` for each seated connection's game, then `SERVICE_STATUS{paused: false, since_ms: 0}`. A connection that authenticates during a pause gets `paused: true` before its `STATE`. |
| **Voided game** (new) | `GAME_END{termination=ABORT_OUTAGE, result_vector=all draws}`. Every command on a voided game gets that ending (or the ended `STATE`), including `RESIGN`. |
| **Client must not retransmit MOVE** (v1.3, amended) | A client MUST NOT resend a `MOVE` frame it has already written to the socket and got no reply for. **Exemption:** a client MAY send a `MOVE` it knows was not applied: one never written to the socket, or one refused with `SERVER_BUSY`. Any other `MOVE_REJECTED` reason and any `ERROR` for the move in flight discards it and sends `RESYNC`. A move whose send got no reply is discarded after a reconnect, and the client reads the `STATE`. |

The server never holds a command: it answers at once (GS-9 section 7). A resend
of a move that did land is still re-acked by the duplicate-MOVE rule.

## 6. Golden corpus

- New vectors: `server/service_status` with `paused` true and false; `game_end` and
  `state` (ENDED) with `ABORT_OUTAGE`; `move_rejected` with `SERVER_BUSY`; `error`
  with `SERVER_BUSY`; an event vector for `GameEnded{ABORT_OUTAGE}`.
- Every v1.3 vector must still reproduce byte-for-byte. `server/error` stays
  `018f05...`: the wire carries the type code `0x8F`, and the serde variant index
  that moves (10 to 11) is used only by the cgo seam's postcard path.
- Negative vectors: `paused` byte `0x02`; `paused == false` with `since_ms != 0`;
  reason `0x08`; error code `0x08`; termination `0x0C`.

## 7. Consumers that change

Rust codec (`protocol/codec`), wasm (`protocol/codec-wasm`), UniFFI
(`protocol/codec-ffi`) and the iOS and Android parity suites, the Go cgo seams
(`event_seam.go`, `message_seam.go`), the game-server fold (`game/events.go`,
already carries `TermAbortOutage`), the web TS mirror
(`clients/web/src/codec/messages.ts`), `protocol/vectors/`, and on fold-in
`PROTOCOL.md` §3.1, §4A.2, §4A.3, §4A.4, §4A.5, §4A.7, §5 and §11.
`platform/ci/check_docs.py` fails until the new codes are in `PROTOCOL.md` §4A.2.

## 8. Build order

1. **This document and ADR-20**, then the other streams' review.
2. **Codec across every consumer** (one PR, as #161 was): Rust enums and
   messages, the golden and negative corpus, wasm, FFI, the Go seams, the TS
   mirror, Swift and Kotlin parity. The store test
   `TestTheCodecCannotYetEncodeAbortOutage` flips to assert success.
3. **Server**: send `SERVICE_STATUS`, map `ErrNoProof` to `SERVER_BUSY`
   (replacing today's `ERROR{INTERNAL}` interim reply).
4. **Web client**: the pending move and the pause notice (GS-9 section 7).
5. GS-9 build step 5 (the switch) only after 2 to 4.

**Rollout constraints (from the codec review).**
- **Rollback.** A v1.3 build cannot decode a stored `GameEnded{ABORT_OUTAGE 0x0B}`: the whole game fails to load. The server must not write `0x0B` until every reader of the event store runs v1.4. Build step 5 (the switch) is gated on this as well as on steps 3 and 4.
- **Web client.** Before step 4 (PR 4, WEB-F01 section 3.6) a v1.4 web client treated `ERROR{SERVER_BUSY}` as a generic sticky error, shows `MOVE_REJECTED{SERVER_BUSY}` as an unknown reject, and drops `SERVICE_STATUS`. That is harmless only while no server sends them, so step 5 must not ship before step 4.
- **What the codec does not enforce.** `ABORT_OUTAGE` requires an all-draws result vector, but the codec only checks that the termination is a known value. The all-draws rule is enforced by the Go fold (`game/statemachine.go`, the `ABORT_OUTAGE` case), not on the wire.

## 9. Acceptance criteria

- [ ] ADR-20 reviewed by S2, S4, S5, S6, PE and the architecture group, and the review recorded here.
- [x] Codec, UniFFI, wasm, the Go seams and the web mirror implement sections 2 to 4.
- [x] Golden corpus per section 6, reproduced byte-for-byte by Rust, Go and wasm.
- [x] Swift (run on the host) and Kotlin (binding compiles; the run is device-gated) parity read `SERVICE_STATUS` and `ABORT_OUTAGE` through the generated bindings.
- [x] The real store persists and reloads `GameEnded{ABORT_OUTAGE}` (codec level, `TestTheCodecEncodesAndReloadsAbortOutage`; the DynamoDB Local run is CI).
- [x] Sections 2 to 4 folded into `PROTOCOL.md` (wire 1.4), docs-check green.
- [x] Section 5 rows for no-proof MOVE, TAKEBACK_ACCEPT and SEEK, and the voided game, folded into `PROTOCOL.md` with the server replies (step 3a).
- [x] Section 5 pause-notice row folded into `PROTOCOL.md` with the notice (step 3b).
- [x] The MOVE-resend exemption folded into `PROTOCOL.md`, with the web client (step 4).
- [x] Web client contract tests for the exemption: no resend after a send with no reply; resend after `SERVER_BUSY`; discard and `RESYNC` for any other reply.

## 10. Open questions

- **Review by the other streams.** ADR-20 is the owner's decision. Whether S4, S5
  and S6 want changes (for example a different reason for a rejected `SEEK`) is
  not recorded.
- **`since_ms` when not paused** is pinned as `0` here; GS-9 is silent.
