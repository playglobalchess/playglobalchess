# S2 · Real-time Play Platform — specs

| Field | Value |
|---|---|
| Stream | S2 · Real-time Play Platform |
| Owner | <stream lead — fill in> |
| Owns (MASTER IDs) | X-2 game server, matchmaking, clocks, reconnection; F-01, F-04, F-06, F-07 |
| Gates this stream feeds | G-E scale proven |

See `../README.md` for how specs relate to `../../MASTER-PLAN.md`, and `../_shared/` for templates + conventions. Cite master IDs; never redefine them. Decisions beyond the master doc → propose a new ADR there.

## Specs in this stream
- **PROTOCOL.md** — WS binary frame + event-store schema + entity model (SPEC-S2-PROTOCOL, **RATIFIED**; the frozen §4A contract, feeds G-D). Covers the WS frame layout (MASTER §VIII.4) — no separate WS-PROTOCOL.md needed.
- **PLAN-CODEC.md** — the ADR-14 wire codec implementation plan (**RATIFIED**).
- **GAME-SERVER.md** — lifecycle, clock, matchmaking, reconnection, codec consumption / OPEN-C4 (SPEC-S2-GAME-SERVER, **RATIFIED** 2026-10-13; feeds G-E). GS-1 (lifecycle + clock core) implemented + merged (PR #34).
- **GAME-SERVER-GS2-ENGINE-CGO.md** — implementation slice of SPEC-S2-GAME-SERVER §3.6/§4: the engine-cgo legality seam (binds the S1 engine into the Go server over cgo, ADR-15; fills GS-1's stubbed `LegalityOracle`). **RATIFIED** 2026-10-13. Implemented + merged (PR #38).
- **GAME-SERVER-GS3-LIVE-SESSION.md** — implementation slice of SPEC-S2-GAME-SERVER §3.5/§3.6/§6.3: the live in-memory game session (owns CurFEN + clocks + folded Zobrist history, drives the GS-1 pipeline against the GS-2 engine, serves reconnection resync, **closes Q-GS5 repetition**). **RATIFIED** 2026-10-13. No new wire bytes, no new ADR; carries one coordinated LegalityOracle/MoveIntent change (Q-GS3B).
- **GAME-SERVER-GS3B-ENDGAME-COMMANDS.md** — implementation slice of SPEC-S2-GAME-SERVER §3.3: adds the `Resign`/`Abort`/`OfferDraw`/`AcceptDraw` session actor commands (appending the already-defined §4A `EvResigned`/`EvAborted`/`EvDrawOffered`/`EvDrawAccepted` events via GS-4's atomic head-append), with their state-machine rules (abort eligibility, draw offer/accept, idempotency). Fills the gap GS-6 surfaced: the wire has these messages but the session had no command to append them. **REVIEW**. No new wire bytes / event types; sequenced BEFORE GS-6 so the transport wires a working surface. Questions namespaced Q-EG1..4 (distinct from GS-3's Q-GS3B).
- **GAME-SERVER-GS4-EVENT-STORE.md** — implementation slice of SPEC-S2-GAME-SERVER §2c / ADR-10: the durable append-only event store replacing the GS-1 MemStore stub (makes NFR-2/NFR-7 real, enables atomic terminal append). **MERGED** (PR #47). Store product: DynamoDB (ADR-16, refining ADR-10, scoped to the event store only).
- **GAME-SERVER-GS5-MATCHMAKING.md** — implementation slice of SPEC-S2-GAME-SERVER §3.4: the Redis-backed seek pool that pairs seekers and writes the opening `GameCreated`+`PlayerJoined` stream to the GS-4 store. **MERGED** (PR #49). Ephemeral store = Redis (ADR-10); fairness tuning parked pending X-4.
- **GAME-SERVER-GS6-WS-TRANSPORT.md** — implementation slice of SPEC-S2-GAME-SERVER §3.5/§3.6/§3.1: the WebSocket edge wiring SEEK→MATCHED, MOVE→MOVE_ACCEPTED, STATE resync, heartbeat, teardown to the merged session/store/matchmaking. **RATIFIED + implemented** (the `internal/transport` package: Conn/Authenticator/TimeControlResolver seams, live-session Registry, nhooyr WS impl). The F-01 transport — a move travels browser↔server. Reconnection is server-push-on-AUTHENTICATE (Option A); two frozen-§4A gaps (no client RESYNC, no server DRAW_OFFERED) are deferred to a queued §4A v1.1 amendment. Makes no lettered gate green.
- **GAME-SERVER-GS8-OWNERSHIP-ROUTING.md** — game ownership, routing between nodes and rebuild after restart or node loss (SPEC-S2-GAME-SERVER-GS8, **DRAFT**; stage 1 approved by the owner 2026-11-27; closes Q-GS2; stage 1 restart recovery (#98), stage 2 multi-node ownership and routing (#173, #98), acceptance test #203).
- **PROTOCOL-V1.1-RESYNC-DRAWOFFERED.md** — §4A v1.1 additive amendment (implements ADR-17, PROPOSED): adds RESYNC (client 0x0A) + DRAW_OFFERED (server 0x87), closing the two §4A v1.0 gaps GS-6 documented. No existing code moves (v1.0 golden vectors stay valid as a regression guard). **REVIEW** — approval-gated on ADR-17; implementation (codec + seam + transport wiring + regenerated corpus + mobile parity) does not start until the owner approves the amendment.
- **GAME-SERVER-GS6A-CODEC-MESSAGE-SEAM.md** — prerequisite slice for GS-6 (mirrors GS-4a): adds `pgc_decode_client` + `pgc_encode_server` to the `codec-cgo` seam and the Go binding, so the transport reads typed `ClientMsg` fields and builds `ServerMsg` frames without hand-rolling §4A bytes (NFR-5). Also lands a write/read-symmetry fix (`encode_server` now rejects out-of-domain discriminants, mirroring `decode_server` — the GS-4a S1 class on the live wire path). **REVIEW**. No new wire bytes; adds no lettered gate.
- **GAME-SERVER-GS9-OUTAGE-CREDIT.md** — clock credit for short outages and abort for long ones, for store outages and node restarts (SPEC-S2-GAME-SERVER-GS9, **DRAFT**; closes Q-GS6f; #207; v0.8, a fresh design built on a service record instead of per-game credits; ADR-20 needed).

## Still to write (P0+)
- MATCHMAKING.md (if the §3.4 model needs more depth than GAME-SERVER carries)
- F-01-play-online.md (the first vertical slice, feature template)

## How to add a spec
1. Copy `../_shared/SPEC-TEMPLATE.md` (system/component) or `../_shared/FEATURE-SPEC-TEMPLATE.md` (an F-xx module) into this folder.
2. Fill the header (Spec ID, Implements, Depends on, Gates).
3. Status `DRAFT → REVIEW → RATIFIED → BUILDING → DONE` per `../_shared/CONVENTIONS.md`.
