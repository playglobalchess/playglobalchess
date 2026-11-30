// The pure game reducer — the correctness heart of the client. It is a pure
// function (state, action) -> state with NO side effects (no socket, no DOM, no
// clock read: the time an action happened arrives IN the action, as `at`): the GameSocket feeds it decoded ServerMsg; the UI feeds it local move
// intents; React renders the result. Purity is what makes it exhaustively
// unit-testable (SPEC-S4-WEB-F01 §6).
//
// Server-authoritative (§VIII.1): the client holds NO truth. Every board change
// is driven by an authoritative ServerMsg (MOVE_ACCEPTED carries the uci —
// §4A v1.2 / ADR-18 — so BOTH seats advance; STATE carries the full FEN fold on
// resync). The one exception is the OPTIMISTIC local move, which is immediately
// REVERTED if the server rejects it (§3.3).

import { type Position, parseFen, applyUci } from "../board/position";
import type { ConnStatus } from "../net/GameSocket";
import {
  type ServerMsg,
  type StateBody,
  type ReasonCode,
  type TerminationCode,
  type ErrorCodeValue,
  Reason,
  Status,
  NO_SEAT,
  ErrorCode,
  serverTag,
} from "../codec/messages";

export type Phase =
  | "idle" // not connected / not seeking
  | "seeking" // SEEK sent, awaiting MATCHED
  | "playing" // in a live game
  | "game_over";

export interface DrawOffer {
  /** seat index that offered the draw (the opponent, from our view). */
  by: number;
}

export interface ClockRun {
  seat: number;
  /** Local monotonic ms at which clocks[seat] was valid. */
  since: number;
}

export interface GameState {
  phase: Phase;
  gameId: string | null;
  mySeat: number | null;
  opponent: string | null;
  position: Position | null;
  /** Authoritative current ply (server). The next MOVE sends ply_expected = ply + 1. */
  ply: number;
  /** Per-seat remaining clock ms (index = seat), as last set by the server (or
   * frozen locally, see clockRun). For the running seat the value is valid at
   * clockRun.since; use displayClocks() to read what to show now. */
  clocks: number[];
  /** The clock that is running (#112): `seat` ticks down from clocks[seat],
   * which was valid at local monotonic time `since` (ms, the action's `at`).
   * null when no clock runs (before the server starts it, after our own move
   * until it is accepted, and once the game is over). Display only: the server
   * stays authoritative and the client never flags. */
  clockRun: ClockRun | null;
  /** A move shown optimistically, awaiting the server's accept/reject. Holds
   * the clocks from before it, so a reject can restart our clock. */
  pendingMove: {
    uci: string;
    prevPosition: Position;
    prevPly: number;
    prevClocks: number[];
    prevClockRun: ClockRun | null;
    /** A MOVE frame carrying it has been written to the socket and nothing has
     * answered it yet. A move that is `sent` is never written again (PROTOCOL
     * section 5, v1.4); one that is not `sent` is unsent and may be released. */
    sent: boolean;
    /** Made while the server was paused or the connection was down, or left
     * unsent by a drop: it is released only when a STATE shows the game still
     * stands at the ply and position it was made on (WEB-F01 section 3.6). */
    held: boolean;
    /** MOVE_REJECTED{SERVER_BUSY} answers for it so far (sets the retry delay). */
    busy: number;
    /** After a SERVER_BUSY, set by paused:false or by the retry timer. */
    retryOk: boolean;
  } | null;
  /** The connection is up (GameSocket status). A move made while it is down is held. */
  connected: boolean;
  /** The server last told this connection SERVICE_STATUS{paused:true}. Reset by a
   * reconnect: the status belongs to the connection (GS-9 section 7). */
  paused: boolean;
  /** While paused or disconnected: the local monotonic time the clocks froze, or
   * null. displayClocks counts no time after it. Display only. */
  frozenAt: number | null;
  /** A reconnect happened in a game and no STATE has arrived since: a move made
   * now is held, because nothing yet says where the game stands (WEB-F01 3.6). */
  awaitingState: boolean;
  /** A pending draw offer FROM the opponent (DRAW_OFFERED), awaiting our accept/decline. */
  drawOffer: DrawOffer | null;
  /** Our own draw offer is pending (GS-7 §6.4). */
  myDrawOffered: boolean;
  /** Ply at which we last offered a draw (the server's 20-ply cooldown, §6.3),
   * or null. Lets the UI disable "Offer draw" when the server would refuse. */
  myLastDrawOfferPly: number | null;
  /** A pending takeback request FROM the opponent, awaiting our accept/decline. */
  incomingTakeback: { by: number; atPly: number } | null;
  /** Our own takeback request is pending. */
  myTakebackSent: { atPly: number } | null;
  /** Whether this game is rated, as we asked in our own SEEK; null when unknown
   * (e.g. after a reload, where only STATE arrives). Takeback is unrated-only. */
  rated: boolean | null;
  /** Set in game_over. */
  result: { termination: TerminationCode; resultVector: number[] } | null;
  /** Last MOVE_REJECTED reason, for the UI to surface; cleared on the next accepted move. */
  lastReject: ReasonCode | null;
  /** Set when the reducer detects a ply gap (a MOVE_ACCEPTED skipped ahead): the
   * GameSocket reads this and sends RESYNC to pull a fresh STATE. Cleared by STATE. */
  needsResync: boolean;
  /** RESYNCs sent for the current needsResync (0 when none is needed). The hook
   * re-sends with backoff until a STATE clears needsResync; the UI suggests a
   * refresh once it climbs. Reset by STATE. */
  resyncAttempts: number;
  /** A protocol/transport Error the UI must surface (e.g. UNSUPPORTED_VERSION →
   * "please refresh"). null when there is no active error. */
  error: ErrorCodeValue | null;
  /** The most recent applied move (for screen-reader announcements). uci is the
   * move, moverSeat the seat that made it. null before any move / after a fold. */
  lastMove: { uci: string; moverSeat: number } | null;
}

export const initialState: GameState = {
  phase: "idle",
  gameId: null,
  mySeat: null,
  opponent: null,
  position: null,
  ply: 0,
  clocks: [],
  clockRun: null,
  pendingMove: null,
  connected: true,
  paused: false,
  frozenAt: null,
  awaitingState: false,
  drawOffer: null,
  myDrawOffered: false,
  myLastDrawOfferPly: null,
  incomingTakeback: null,
  myTakebackSent: null,
  rated: null,
  result: null,
  lastReject: null,
  needsResync: false,
  resyncAttempts: 0,
  error: null,
  lastMove: null,
};

export type Action =
  | { kind: "seek"; rated?: boolean } // user clicked Play
  // Local echoes of our own prompt actions: the server tells only the OTHER seat,
  // so the sender records its own pending/declined state here. A STATE push
  // (the server's answer to an ignored action) overwrites them.
  | { kind: "localOfferDraw" }
  | { kind: "localDeclineDraw" }
  | { kind: "localRequestTakeback" }
  | { kind: "localDeclineTakeback" }
  | { kind: "resyncSent" } // the hook sent a RESYNC for needsResync
  | { kind: "conn"; status: ConnStatus; at: number } // the socket's status changed
  | { kind: "moveSent" } // the hook wrote the pending MOVE frame to the socket
  | { kind: "moveUnwritten" } // the socket refused the write: treat as a busy answer
  | { kind: "moveRetry" } // the SERVER_BUSY retry timer fired
  // `at` is the local monotonic time (ms) the action happened: the clock anchor
  // (#112). REQUIRED, so a dispatch path that forgets it is a type error rather
  // than an anchor at 0 that silently shows the running clock as 0:00.
  | { kind: "localMove"; uci: string; at: number } // user made a board move (optimistic)
  | { kind: "server"; msg: ServerMsg; at: number }; // a decoded ServerMsg arrived

/** Pure reducer. */
export function reduce(state: GameState, action: Action): GameState {
  switch (action.kind) {
    case "seek":
      return { ...initialState, ...connScoped(state), phase: "seeking", rated: action.rated ?? null };

    case "localOfferDraw":
      // An offer while the opponent's is pending IS the accept (GAME_END follows).
      // An accept of the opponent's offer, or an offer the server would refuse
      // (canOfferDraw false), records nothing: no false "waiting" line.
      if (state.drawOffer != null || !canOfferDraw(state)) return state;
      return { ...state, myDrawOffered: true, myLastDrawOfferPly: state.ply };
    case "localDeclineDraw":
      return { ...state, drawOffer: null, myDrawOffered: false };
    case "localRequestTakeback":
      if (state.phase !== "playing" || state.incomingTakeback != null) return state;
      return { ...state, myTakebackSent: { atPly: state.ply } };
    case "localDeclineTakeback":
      return { ...state, incomingTakeback: null };

    case "resyncSent":
      return state.needsResync ? { ...state, resyncAttempts: state.resyncAttempts + 1 } : state;

    case "conn": {
      const connected = action.status === "connected";
      if (connected === state.connected) return state;
      let next: GameState = { ...state, connected };
      if (connected && state.phase === "playing" && state.gameId != null) next.awaitingState = true;
      if (!connected) {
        // The status belongs to the connection: a new one starts with none.
        next.paused = false;
        const pm = state.pendingMove;
        if (pm != null && pm.sent) {
          // Written, then the connection dropped with no reply: it may have
          // landed. Never resent; the reconnect's STATE is the truth (PROTOCOL
          // section 5, v1.4).
          next = discardPending(next);
        } else if (pm != null) {
          next.pendingMove = { ...pm, held: true, retryOk: false };
        }
      }
      return refreeze(next, action.at);
    }

    case "moveSent": {
      const pm = state.pendingMove;
      if (pm == null || pm.sent) return state;
      return { ...state, pendingMove: { ...pm, sent: true, retryOk: false } };
    }

    case "moveUnwritten": {
      const pm = state.pendingMove;
      if (pm == null || pm.sent) return state;
      return { ...state, pendingMove: { ...pm, busy: pm.busy + 1, retryOk: false } };
    }

    case "moveRetry": {
      const pm = state.pendingMove;
      if (pm == null || pm.sent || pm.retryOk) return state;
      return { ...state, pendingMove: { ...pm, retryOk: true } };
    }

    case "localMove": {
      // Optimistic: show the move now, remember how to revert. Only legal while
      // playing, it's our turn, and no move is already pending.
      if (state.phase !== "playing" || state.position == null || state.pendingMove != null) {
        return state;
      }
      // Defense in depth: only apply optimistically on OUR turn. seat 0 = white,
      // seat 1 = black; position.turn is the side to move. The board UI should
      // not offer a move off-turn, but a stray action must not optimistically
      // apply (it would only earn a NOT_YOUR_TURN reject).
      const myTurn =
        (state.mySeat === 0 && state.position.turn === "w") ||
        (state.mySeat === 1 && state.position.turn === "b");
      if (!myTurn) {
        return state;
      }
      const prevPosition = state.position;
      const prevPly = state.ply;
      let optimistic: Position;
      try {
        optimistic = applyUci(prevPosition, action.uci);
      } catch {
        // A malformed local move string — ignore it (the board UI should not
        // have produced it; never crash the reducer).
        return state;
      }
      // Our clock stops the moment we move, as on chess.com (#112): freeze the
      // shown value until MOVE_ACCEPTED sets the authoritative one.
      return {
        ...state,
        position: optimistic,
        clocks: displayClocks(state, action.at),
        clockRun: null,
        pendingMove: {
          uci: action.uci,
          prevPosition,
          prevPly,
          prevClocks: state.clocks,
          prevClockRun: state.clockRun,
          sent: false,
          // Made while the server is paused or the connection is down: shown, not
          // sent, and released only by a STATE that matches (WEB-F01 section 3.6).
          held: state.paused || !state.connected || state.awaitingState,
          busy: 0,
          retryOk: false,
        },
        lastReject: null,
      };
    }

    case "server":
      return reduceServer(state, action.msg, action.at);
  }
}

/** The clocks to SHOW at local monotonic time `now`: the running seat's value
 * minus the time since its anchor, clamped at 0. Display only (#112). */
export function displayClocks(
  s: Pick<GameState, "clocks" | "clockRun"> & { frozenAt?: number | null },
  now: number,
): number[] {
  const out = s.clocks.slice();
  const run = s.clockRun;
  // While the server is paused or the connection is down no time is counted
  // after the moment the clocks froze (WEB-F01 section 3.6).
  const t = s.frozenAt != null ? Math.min(now, s.frozenAt) : now;
  if (run != null && run.seat < out.length) {
    out[run.seat] = Math.max(0, (out[run.seat] ?? 0) - Math.max(0, t - run.since));
  }
  return out;
}

/** The fields that belong to the connection, not to a game: kept across a new SEEK or MATCHED. */
function connScoped(s: GameState): Pick<GameState, "connected" | "paused" | "frozenAt"> {
  return { connected: s.connected, paused: s.paused, frozenAt: s.frozenAt };
}

/** Freeze the shown clocks when the server pauses or the connection drops, and
 * thaw them (re-anchored at `at`) when neither holds any more. */
function refreeze(s: GameState, at: number): GameState {
  const frozen = s.paused || !s.connected;
  if (frozen && s.frozenAt == null) return { ...s, frozenAt: at };
  if (!frozen && s.frozenAt != null) {
    const pm = s.pendingMove;
    return {
      ...s,
      pendingMove:
        pm == null
          ? pm
          : {
              ...pm,
              prevClocks: displayClocks({ clocks: pm.prevClocks, clockRun: pm.prevClockRun, frozenAt: s.frozenAt }, at),
              prevClockRun: pm.prevClockRun != null ? { seat: pm.prevClockRun.seat, since: at } : null,
            },
      clocks: displayClocks(s, at),
      clockRun: s.clockRun != null ? { seat: s.clockRun.seat, since: at } : null,
      frozenAt: null,
    };
  }
  return s;
}

/** Drop the pending move and show the position, ply and clocks from before it. */
function discardPending(s: GameState): GameState {
  const pm = s.pendingMove;
  if (pm == null) return s;
  return {
    ...s,
    position: pm.prevPosition,
    ply: pm.prevPly,
    clocks: pm.prevClocks,
    clockRun: pm.prevClockRun,
    pendingMove: null,
  };
}

/** Same board and side to move. Position keeps no castling or en-passant state
 * and no FEN after a move, so this is all a client can compare. */
export function samePosition(a: Position, b: Position): boolean {
  return a.turn === b.turn && a.board.length === b.board.length && a.board.every((sq, i) => sq === b.board[i]);
}

/** Whether the unsent pending move may be written to the socket now (WEB-F01
 * section 3.6). Pure: the hook sends when this turns true and then dispatches
 * moveSent. A move made on a healthy connection is released at once; a held
 * one waits for a matching STATE; one the server refused as busy waits for
 * paused:false or its retry timer. */
export function releasable(s: GameState): boolean {
  const pm = s.pendingMove;
  if (pm == null || pm.sent || s.phase !== "playing" || !s.connected || s.paused) return false;
  if (pm.held) return false;
  return pm.busy === 0 || pm.retryOk;
}

/** The anchor a server body (MATCHED / STATE) gives: running_seat from `at`. */
function runFromBody(b: StateBody, at: number): ClockRun | null {
  if (b.running_seat === NO_SEAT || b.running_seat >= b.clocks.length) return null;
  return { seat: b.running_seat, since: at };
}

function reduceServer(state: GameState, msg: ServerMsg, at: number): GameState {
  const tag = serverTag(msg);
  switch (tag) {
    case "Matched": {
      const m = (msg as { Matched: { game_id: string; seat_idx: number; opponent: string; start_state: StateBody } }).Matched;
      return {
        ...initialState,
        ...connScoped(state),
        rated: state.rated, // from our own SEEK; MATCHED does not carry it
        phase: "playing",
        gameId: m.game_id,
        mySeat: m.seat_idx,
        opponent: m.opponent,
        position: parseFen(m.start_state.fen),
        // v1.3: the server's ply is in the body (no FEN inference).
        ply: m.start_state.ply,
        clocks: m.start_state.clocks.slice(),
        clockRun: runFromBody(m.start_state, at),
      };
    }

    case "MoveAccepted": {
      const a = (msg as { MoveAccepted: { game_id: string; ply: number; uci: string; clock_after_ms: number } }).MoveAccepted;
      // §4A v1.2: carries the authoritative uci and is sent to BOTH seats.
      if (state.position == null) return state;

      // BASE = the board BEFORE any optimistic move. We always reconcile against
      // the server from this base, never on top of an un-confirmed optimistic
      // move — so an accept whose uci differs from our pending move (a race, a
      // stale frame, the opponent's move arriving while ours is pending) can
      // never leave the optimistic move AND the server move both on the board.
      const base = state.pendingMove != null ? state.pendingMove.prevPosition : state.position;
      const basePly = state.pendingMove != null ? state.pendingMove.prevPly : state.ply;

      // Ply-contiguity / idempotency guard. a.ply is the ply AFTER the move, so
      // a fresh move advances basePly by exactly one. Anything else is a
      // duplicate (replay / at-least-once delivery) or an out-of-order/gap frame
      // — do NOT apply it a second time (that corrupts the board) and do NOT
      // jump the ply. A gap flips needsResync so the socket can request STATE.
      if (a.ply !== basePly + 1) {
        // Clear a now-moot pending move (it was superseded or already applied),
        // and ask for a resync when we are behind (a gap), not on a stale replay.
        return {
          ...state,
          // A moot optimistic move (a duplicate or gap accept superseded it)
          // froze our clock; restart it from its anchor, as on a reject, so it
          // does not stand still until the resync STATE arrives.
          ...(state.pendingMove != null
            ? { clocks: state.pendingMove.prevClocks, clockRun: state.pendingMove.prevClockRun }
            : {}),
          pendingMove: null,
          needsResync: a.ply > basePly + 1 ? true : state.needsResync,
        };
      }

      // Apply exactly ONE authoritative move onto the base position.
      let position: Position;
      try {
        position = applyUci(base, a.uci);
      } catch {
        // A server-accepted move that we cannot apply mechanically should never
        // happen; ask for a resync rather than show a wrong board.
        return { ...state, pendingMove: null, needsResync: true };
      }

      // Mover seat from PLY PARITY (race-proof, independent of board state):
      // ply 1 = white's first move, so odd ply ⇒ white (seat 0) just moved.
      // Seat↔color: seat 0 = white, seat 1 = black (§4A.8 v1 2-seat).
      const clocks = (state.pendingMove != null ? state.pendingMove.prevClocks : state.clocks).slice();
      const moverSeat = a.ply % 2 === 1 ? 0 : 1;
      if (moverSeat < clocks.length) {
        clocks[moverSeat] = a.clock_after_ms;
      }
      // The mover's clock stops; the other seat's starts now (#112). Not after
      // the game is over (a GAME_END that overtook this frame, #92), and not
      // before both seats have moved: each side's first move is clockless and
      // the clocks start after ply 2 (#124, GS-7 §3.5).
      const nextSeat = (moverSeat + 1) % 2;
      const clockRun: ClockRun | null =
        state.phase === "playing" && a.ply >= 2 && nextSeat < clocks.length ? { seat: nextSeat, since: at } : null;
      // GS-7 §6.4: a NEW move by the opponent declines our pending prompts; a
      // new move by us declines theirs. (A duplicate MOVE_ACCEPTED, a re-ack,
      // returned above without clearing anything.)
      const mine = moverSeat === state.mySeat;
      return {
        ...state,
        position,
        ply: a.ply,
        clocks,
        clockRun,
        pendingMove: null,
        lastReject: null,
        lastMove: { uci: a.uci, moverSeat },
        ...(mine
          ? { drawOffer: null, incomingTakeback: null }
          : { myDrawOffered: false, myTakebackSent: null }),
      };
    }

    case "MoveRejected": {
      const r = (msg as { MoveRejected: { game_id: string; ply_expected: number; reason: ReasonCode } }).MoveRejected;
      // A StalePly reject is precisely the signal that our ply is behind the
      // server — raise needsResync so the hook pulls a fresh STATE (which
      // restores ply). Without this, a reject with no pending move leaves us
      // wedged at a stale ply with no recovery trigger.
      const stale = r.reason === Reason.StalePly;
      const pm = state.pendingMove;
      // v1.4: SERVER_BUSY means the move was NOT applied (no fresh proof). The
      // one move in flight goes back to unsent, still shown on the board, and is
      // released on paused:false or by the retry timer (WEB-F01 section 3.6). A
      // busy answer with nothing in flight is not for us to act on.
      if (r.reason === Reason.ServerBusy) {
        if (pm == null || !pm.sent) return state;
        // The server answers with the game's current ply: a busy for any other
        // ply belongs to an earlier move that was already dropped.
        if (r.ply_expected !== pm.prevPly) return state;
        return { ...state, pendingMove: { ...pm, sent: false, busy: pm.busy + 1, retryOk: false } };
      }
      // A reject cannot be for a move that was never written: leave it held.
      if (pm != null && !pm.sent) {
        return { ...state, needsResync: stale ? true : state.needsResync };
      }
      // Any other reason for the move in flight discards it and asks for the
      // STATE, which is the truth (PROTOCOL section 5, v1.4).
      if (pm != null) {
        return { ...discardPending(state), lastReject: r.reason, needsResync: true };
      }
      return { ...state, lastReject: r.reason, needsResync: stale ? true : state.needsResync };
    }

    case "State": {
      // Authoritative resync: rebuild the board from the FEN fold. Drops any
      // optimistic/pending state — the server's STATE is the truth.
      const s = (msg as { State: { game_id: string; state: StateBody } }).State;
      const b = s.state;
      // v1.3: STATE alone is enough to resume (#101) — seat, ply, status,
      // result and every pending prompt come from the body, not from memory.
      const mySeat = b.you_seat === NO_SEAT ? null : b.you_seat;
      const ended = b.status === Status.Ended;
      const seatOrNull = (v: number) => (v === NO_SEAT ? null : v);
      const drawBy = seatOrNull(b.pending_draw_by);
      const tbBy = seatOrNull(b.takeback_by);
      const folded = parseFen(s.state.fen);
      // An UNSENT pending move survives a STATE only if the game still stands at
      // the ply and position it was made on; the move goes back on top of the
      // new position, now released from its hold. Anything else (a move in
      // flight, a game that moved on) is dropped: the STATE is the truth.
      const pm = state.pendingMove;
      let kept: GameState["pendingMove"] = null;
      let position = folded;
      if (pm != null && !pm.sent && !ended && b.ply === pm.prevPly && samePosition(folded, pm.prevPosition)) {
        try {
          position = applyUci(folded, pm.uci);
          kept = { ...pm, prevPosition: folded, prevClocks: b.clocks.slice(), prevClockRun: runFromBody(b, at), held: false };
        } catch {
          position = folded;
        }
      }
      return {
        ...state,
        phase: ended ? "game_over" : "playing",
        gameId: s.game_id,
        mySeat,
        result: ended ? { termination: b.termination as TerminationCode, resultVector: b.result_vector.slice() } : null,
        drawOffer: drawBy != null && drawBy !== mySeat ? { by: drawBy } : null,
        myDrawOffered: drawBy != null && drawBy === mySeat,
        incomingTakeback: tbBy != null && tbBy !== mySeat ? { by: tbBy, atPly: b.takeback_at_ply } : null,
        myTakebackSent: tbBy != null && tbBy === mySeat ? { atPly: b.takeback_at_ply } : null,
        // A rewind drops cooldown entries above the new ply (§5.5).
        myLastDrawOfferPly:
          state.myLastDrawOfferPly != null && state.myLastDrawOfferPly > b.ply ? null : state.myLastDrawOfferPly,
        // A STATE with a LOWER ply than ours (after a takeback rewind) is valid:
        // the fold below replaces the board, ply and clocks wholesale.
        position,
        // CRITICAL: restore ply — it is exactly what a gap desynchronized. If it
        // stayed stale, the next MOVE would send ply_expected = stale+1 and be
        // rejected StalePly forever. v1.3 STATE carries the server ply directly.
        ply: s.state.ply,
        // A kept move stops our clock, as localMove does.
        clocks: kept != null ? displayClocks({ clocks: b.clocks, clockRun: runFromBody(b, at) }, at) : s.state.clocks.slice(),
        clockRun: ended || kept != null ? null : runFromBody(b, at),
        pendingMove: kept,
        awaitingState: false,
        needsResync: false,
        resyncAttempts: 0,
        // A fresh authoritative STATE means the connection is healthy again, so
        // a recoverable error is cleared too (an unsupported version is not).
        lastReject: null,
        error: state.error === ErrorCode.UnsupportedVersion ? state.error : null,
        // A fold has no meaningful "most recent move" — clear it so the
        // screen-reader announcement does not re-read a stale pre-resync move.
        lastMove: null,
      };
    }

    case "DrawOffered": {
      const d = (msg as { DrawOffered: { game_id: string; by: number } }).DrawOffered;
      return { ...state, drawOffer: { by: d.by } };
    }

    case "DrawDeclined":
      // The other seat declined our offer, or withdrew theirs (§6.3).
      return { ...state, drawOffer: null, myDrawOffered: false };

    case "TakebackOffered": {
      const o = (msg as { TakebackOffered: { game_id: string; seat_idx: number; at_ply: number } }).TakebackOffered;
      return { ...state, incomingTakeback: { by: o.seat_idx, atPly: o.at_ply } };
    }

    case "TakebackDeclined":
      // The other seat declined our request, or cancelled theirs (§5.2).
      return { ...state, incomingTakeback: null, myTakebackSent: null };

    case "GameEnd": {
      const g = (msg as { GameEnd: { game_id: string; result_vector: number[]; termination: TerminationCode; rating_delta: number[] } }).GameEnd;
      return {
        ...state,
        phase: "game_over",
        // Freeze the shown clocks where they are; nothing runs any more.
        clocks: displayClocks(state, at),
        clockRun: null,
        pendingMove: null,
        drawOffer: null,
        myDrawOffered: false,
        incomingTakeback: null,
        myTakebackSent: null,
        needsResync: false,
        lastReject: null,
        result: { termination: g.termination, resultVector: g.result_vector.slice() },
      };
    }

    case "ServiceStatus": {
      const m = (msg as { ServiceStatus: { paused: boolean; since_ms: bigint } }).ServiceStatus;
      if (m.paused === state.paused) return state;
      const pm = state.pendingMove;
      // paused:false releases a move left unsent (a busy one waits on nothing else).
      const next: GameState = {
        ...state,
        paused: m.paused,
        pendingMove: !m.paused && pm != null && !pm.sent ? { ...pm, retryOk: true } : pm,
        // A move held since before this pause ended has seen no STATE since it
        // was made: ask for one, or it would stay held for good.
        needsResync: !m.paused && pm != null && !pm.sent && pm.held ? true : state.needsResync,
      };
      return refreeze(next, at);
    }

    case "Pong":
      // Clock-sync pong; no game-state change in this slice (latency display later).
      return state;

    case "Error": {
      // Surface the error to the UI (e.g. UNSUPPORTED_VERSION → "please
      // refresh"). The GameSocket also closes the socket on UNSUPPORTED_VERSION;
      // here we record the code so GameView can render the right message rather
      // than only a generic "disconnected" status.
      const e = (msg as { Error: { code: ErrorCodeValue; msg: string } }).Error;
      // Any ERROR for the move in flight discards it and asks for the STATE. A
      // SERVER_BUSY error is about a SEEK or a takeback accept, never the move.
      if (state.pendingMove?.sent && e.code !== ErrorCode.ServerBusy) {
        const dropped = { ...discardPending(state), needsResync: true };
        return e.code === ErrorCode.Internal ? dropped : { ...dropped, error: e.code };
      }
      // INTERNAL during a game (e.g. "move not confirmed": the server could not
      // tell whether our move was saved) is recoverable: ask for STATE, which
      // says whether the move is in the game, instead of showing an error. The
      // client must not resend the move (PROTOCOL §5). An INTERNAL answer to
      // that RESYNC (the same outage) keeps it pending: the hook retries with
      // backoff, so there is no tight loop and no dead end.
      if (e.code === ErrorCode.Internal && state.phase === "playing" && state.gameId != null) {
        return { ...state, needsResync: true };
      }
      return { ...state, error: e.code };
    }

    default:
      // Exhaustiveness: a new ServerMsg variant must be handled explicitly.
      return state;
  }
}

/** The server's §6.3 draw-offer gate as far as the client can see it: a live
 * game at ply >= 2, no offer of ours pending, and none of ours in the last 20
 * plies. (After a reload the last-offer ply is unknown; a refused offer is then
 * answered by a STATE push, which keeps the UI honest.) */
export function canOfferDraw(s: GameState): boolean {
  if (s.phase !== "playing" || s.gameId == null || s.myDrawOffered || s.ply < 2) return false;
  return s.myLastDrawOfferPly == null || s.myLastDrawOfferPly < s.ply - 20;
}
