// useGame — the React glue that binds the GameSocket (I/O) to the pure reducer
// (truth), and nothing else. It is the ONE place the two load-bearing units
// meet, so it is deliberately thin and side-effect-disciplined:
//
//   • It owns the reducer state via useReducer(reduce, initialState).
//   • It constructs ONE GameSocket whose onServerMsg dispatches {kind:"server"}
//     into the reducer — the socket feeds the reducer, never the other way.
//   • It wires the step-4 DEFERRED seam: when the reducer sets needsResync
//     (a ply gap, or INTERNAL during a game), this hook calls sock.resync(gameId). GameSocket
//     never observes reducer output itself (§ its own doc); that observation
//     lives here, because only this layer sees both the state and the socket.
//   • It exposes a small command surface (connect/seek/move/resign/offerDraw/
//     acceptDraw) the UI calls — each of which is a socket send plus, for a
//     local move, the optimistic reducer dispatch.
//
// Correctness notes that an independent reviewer should check:
//   - The GameSocket is created ONCE (useRef + an effect that connects on mount
//     and close()s on unmount), NOT re-created per render — a per-render socket
//     would reconnect-storm. React 19 StrictMode double-invokes effects in dev;
//     the effect's cleanup close() + GameSocket.connect()'s own teardown make
//     the double-mount safe.
//   - needsResync is answered by a RESYNC at once, then re-sent with backoff
//     (1, 2, 4, 8 s, capped) until a STATE clears the flag. A RESYNC can fail
//     (INTERNAL from the same outage) or go unanswered, so a single send could
//     leave the board frozen on an unconfirmed move; the backoff keeps the
//     retry rate low. STATE clears the flag; this hook never clears it, it
//     only counts sends (resyncSent), and the effect keys on that count, not on
//     every render.
//   - move() only applies the optimistic reducer dispatch. The MOVE frame is
//     written by the release effect once the reducer says it may go out
//     (reducer.releasable), with ply_expected = the ply the move was made at + 1.
//     A move is written at most once; see WEB-F01 section 3.6.

import { useCallback, useEffect, useReducer, useRef, useState } from "react";
import { reduce, initialState, canOfferDraw, releasable, type GameState } from "./reducer";
import { monotonicNow } from "./monotonic";

/** RESYNC retry backoff while needsResync stays up: 1, 2, 4, 8 s, then every 8 s. */
const RESYNC_BACKOFF_MS = 1000;
const RESYNC_BACKOFF_CAP_MS = 8000;
/** SERVER_BUSY retry delay for the move in flight: 1 s, doubling, capped at 8 s. */
const MOVE_RETRY_MS = 1000;
const MOVE_RETRY_CAP_MS = 8000;
/** After this many RESYNCs without a STATE, the UI suggests refreshing. */
export const RESYNC_SLOW_AFTER = 3;
import {
  GameSocket,
  type ConnStatus,
  type SocketFactory,
} from "../net/GameSocket";
import type { ServerMsg } from "../codec/messages";

export interface UseGameOptions {
  url: string;
  token: string;
  /** Injected socket factory for tests; real WebSocket in the browser. */
  factory?: SocketFactory;
}

export interface GameCommands {
  seek: (poolId: string, timeControl: string, rated: boolean) => void;
  move: (uci: string) => void;
  resign: () => void;
  offerDraw: () => void;
  /** Accept a pending draw offer (sends OFFER_DRAW back — mutual agreement). */
  acceptDraw: () => void;
  /** Decline the opponent's draw offer (§4A v1.3 DECLINE_DRAW). */
  declineDraw: () => void;
  /** Request a takeback (unrated only; the opponent must accept). */
  requestTakeback: () => void;
  /** Accept / decline the opponent's pending takeback request. */
  acceptTakeback: () => void;
  declineTakeback: () => void;
}

export interface UseGameResult {
  state: GameState;
  status: ConnStatus;
  commands: GameCommands;
}

/**
 * Bind a GameSocket to the pure reducer for the lifetime of the component.
 * Connects on mount, closes on unmount.
 */
export function useGame(opts: UseGameOptions): UseGameResult {
  const [state, dispatch] = useReducer(reduce, initialState);

  // The socket is a stable instance across renders. useRef (not useState) so
  // mutating it never triggers a render; it is created lazily on first mount.
  const sockRef = useRef<GameSocket | null>(null);
  // A plain React state slot for the connection status line.
  const [status, setStatus] = useStatus();

  // Keep the latest reducer state readable from stable callbacks WITHOUT
  // re-creating them each render (which would re-run the connect effect). The
  // ref mirrors `state` after each commit (in an effect, never during render —
  // reading/writing a ref during render is a React anti-pattern); callbacks
  // read sockRef/stateRef, so their identity is stable and the mount effect
  // runs exactly once.
  const stateRef = useRef(state);
  useEffect(() => {
    stateRef.current = state;
  }, [state]);


  // --- construct + connect the socket exactly once (mount) -----------------
  useEffect(() => {
    const sock = new GameSocket({
      url: opts.url,
      token: opts.token,
      // Only include `factory` when provided — exactOptionalPropertyTypes
      // forbids passing an explicit `undefined` to an optional field.
      ...(opts.factory != null ? { factory: opts.factory } : {}),
      onServerMsg: (msg: ServerMsg) => dispatch({ kind: "server", msg, at: monotonicNow() }),
      onStatus: (s) => {
        setStatus(s);
        dispatch({ kind: "conn", status: s, at: monotonicNow() });
      },
    });
    sockRef.current = sock;
    // DEFER the connect by a tick in the REAL-WebSocket path. React StrictMode
    // (dev) double-invokes this effect: mount → cleanup → mount, synchronously.
    // An eager connect on the discarded first mount opens a socket and closes it
    // immediately — and through a dev-server WS proxy that half-open upgrade
    // orphans the proxy's upstream pipe (server write → EPIPE, killing the real
    // second socket too). Deferring to a 0ms timer and cancelling it in cleanup
    // means the discarded mount never opens a socket; only the surviving mount
    // connects. Tests inject a `factory` (a synchronous fake with no proxy and
    // no real upgrade) and want connect to happen now — so defer only when there
    // is no injected factory (i.e. the real browser WebSocket).
    if (opts.factory != null) {
      sock.connect();
      return () => {
        sock.close();
        sockRef.current = null;
      };
    }
    let connected = false;
    const timer = setTimeout(() => {
      connected = true;
      sock.connect();
    }, 0);
    return () => {
      clearTimeout(timer);
      if (connected) sock.close();
      sockRef.current = null;
    };
    // url/token/factory identify the connection; changing them re-connects.
  }, [opts.url, opts.token, opts.factory, setStatus]);

  // --- wire the deferred needsResync → resync seam -------------------------
  // When the reducer raises needsResync (a ply gap, or an INTERNAL during a
  // game), ask the server for a fresh STATE now, then again with backoff while
  // the flag stays up: each send bumps resyncAttempts, which re-runs this
  // effect to schedule the next. A STATE clears the flag (and the count), so the
  // pending timer is cancelled and a LATER need starts again from an immediate send.
  useEffect(() => {
    if (!state.needsResync || state.gameId == null) return;
    const gameId = state.gameId;
    const send = () => {
      sockRef.current?.resync(gameId);
      dispatch({ kind: "resyncSent" });
    };
    if (state.resyncAttempts === 0) {
      send();
      return;
    }
    const delay = Math.min(RESYNC_BACKOFF_MS * 2 ** (state.resyncAttempts - 1), RESYNC_BACKOFF_CAP_MS);
    const timer = setTimeout(send, delay);
    return () => clearTimeout(timer);
  }, [state.needsResync, state.gameId, state.resyncAttempts]);

  // --- release the pending move (WEB-F01 section 3.6) ----------------------
  // The reducer decides WHEN an unsent pending move may go out (`releasable`: a
  // healthy connection, no pause, no hold, no busy back-off); this effect only
  // writes it and reports the write. A move that was written is never written
  // again: the reducer drops it on a drop or any other reply. The effect keys on
  // `releasable` and the move's identity (uci, ply, busy count), so a re-render
  // never sends twice, and moveSent turns `releasable` off at once.
  const pm = state.pendingMove;
  const releaseNow = releasable(state);
  const pmKey = pm != null ? `${pm.uci}|${pm.prevPly}|${pm.busy}` : "";
  useEffect(() => {
    if (!releaseNow) return;
    const s = stateRef.current;
    const m = s.pendingMove;
    if (m == null || s.gameId == null) return;
    let written = false;
    try {
      written = sockRef.current?.move(s.gameId, m.prevPly + 1, m.uci) === true;
    } catch {
      written = false;
    }
    dispatch({ kind: written ? "moveSent" : "moveUnwritten" });
  }, [releaseNow, pmKey]);

  // After a SERVER_BUSY the move is retried after 1 s, doubling to 8 s, unless
  // paused:false releases it first.
  const retryWait = pm != null && !pm.sent && pm.busy > 0 && !pm.retryOk;
  const busyCount = pm?.busy ?? 0;
  useEffect(() => {
    if (!retryWait) return;
    const delay = Math.min(MOVE_RETRY_MS * 2 ** (busyCount - 1), MOVE_RETRY_CAP_MS);
    const timer = setTimeout(() => dispatch({ kind: "moveRetry" }), delay);
    return () => clearTimeout(timer);
  }, [retryWait, busyCount]);

  // --- command surface the UI calls ----------------------------------------
  const seek = useCallback((poolId: string, timeControl: string, rated: boolean) => {
    sockRef.current?.seek(poolId, timeControl, rated);
    dispatch({ kind: "seek", rated });
  }, []);

  const move = useCallback((uci: string) => {
    const s = stateRef.current;
    if (s.phase !== "playing" || s.gameId == null || s.position == null) return;
    // Enforce the reducer's OWN preconditions here, not just in the view: a MOVE
    // frame must never go to the wire without a corresponding optimistic apply.
    //  - a move is already pending (awaiting accept/reject) → the reducer would
    //    drop the localMove, so sending another frame risks two frames with the
    //    same ply_expected. Refuse.
    //  - it is not our turn → the reducer drops the localMove; a send would only
    //    earn a NOT_YOUR_TURN reject. Refuse.
    // This closes the double-send/off-turn window the view's board gate also
    // guards, so a direct commands.move() cannot bypass the contract.
    if (s.pendingMove != null) return;
    const myTurn =
      (s.mySeat === 0 && s.position.turn === "w") ||
      (s.mySeat === 1 && s.position.turn === "b");
    if (!myTurn) return;
    // Optimistic local apply. The MOVE frame is written by the release effect
    // above, as soon as the reducer says the move may go out (at once on a healthy
    // connection; held while the server is paused or the connection is down).
    dispatch({ kind: "localMove", uci, at: monotonicNow() });
  }, []);

  const resign = useCallback(() => {
    const s = stateRef.current;
    if (s.gameId != null) sockRef.current?.resign(s.gameId);
  }, []);

  const offerDraw = useCallback(() => {
    const s = stateRef.current;
    if (s.gameId == null || s.phase !== "playing") return;
    // Accepting the opponent's offer is always allowed; a new offer only when
    // the server would accept it (canOfferDraw).
    if (s.drawOffer == null && !canOfferDraw(s)) return;
    dispatch({ kind: "localOfferDraw" });
    sockRef.current?.offerDraw(s.gameId);
  }, []);

  const declineDraw = useCallback(() => {
    const s = stateRef.current;
    if (s.gameId == null || s.drawOffer == null) return;
    dispatch({ kind: "localDeclineDraw" });
    sockRef.current?.declineDraw(s.gameId);
  }, []);

  const requestTakeback = useCallback(() => {
    const s = stateRef.current;
    if (!canRequestTakeback(s)) return;
    dispatch({ kind: "localRequestTakeback" });
    sockRef.current?.requestTakeback(s.gameId as string);
  }, []);

  const acceptTakeback = useCallback(() => {
    const s = stateRef.current;
    if (s.gameId == null || s.incomingTakeback == null) return;
    // The server answers with STATE to both seats (the rewound position).
    sockRef.current?.acceptTakeback(s.gameId, s.incomingTakeback.atPly);
  }, []);

  const declineTakeback = useCallback(() => {
    const s = stateRef.current;
    if (s.gameId == null || s.incomingTakeback == null) return;
    const at = s.incomingTakeback.atPly;
    dispatch({ kind: "localDeclineTakeback" });
    sockRef.current?.declineTakeback(s.gameId, at);
  }, []);

  const acceptDraw = useCallback(() => {
    // Accepting a draw = sending our own OFFER_DRAW (mutual agreement, §4A v1):
    // there is no distinct ACCEPT frame in the frozen set — a matching offer
    // from both seats is the agreement. The server resolves it to GAME_END.
    const s = stateRef.current;
    if (s.gameId != null && s.drawOffer != null) sockRef.current?.offerDraw(s.gameId);
  }, []);

  return {
    state,
    status,
    commands: { seek, move, resign, offerDraw, acceptDraw, declineDraw, requestTakeback, acceptTakeback, declineTakeback },
  };
}

// Small local hook so status lives in React state (triggers a re-render of the
// status line) while the socket itself stays in a ref. Split out only for
// readability; its identity (setStatus) is stable across renders.
function useStatus(): [ConnStatus, (s: ConnStatus) => void] {
  const [status, setStatus] = useState<ConnStatus>("connecting");
  return [status, setStatus];
}

/** A takeback can be requested in a live UNRATED game once both seats have
 * moved (ply >= 2), with no request pending either way (GS-7 §5.2 step 1). */
export function canRequestTakeback(s: GameState): boolean {
  return (
    s.phase === "playing" &&
    s.gameId != null &&
    s.rated === false &&
    s.ply >= 2 &&
    s.myTakebackSent == null &&
    s.incomingTakeback == null
  );
}
