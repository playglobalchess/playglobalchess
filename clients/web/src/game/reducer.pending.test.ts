import { describe, it, expect } from "vitest";
import { reduce, initialState, releasable, displayClocks, type GameState } from "./reducer";
import { squareToIndex } from "../board/position";
import { Reason, ErrorCode, type ServerMsg } from "../codec/messages";
import { sb } from "../test/stateBody";

// WEB-F01 section 3.5 / PROTOCOL section 5 (v1.4): the client holds the move.

const START_FEN = "rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBNR w KQkq - 0 1";
const GID = "f47ac10b-58cc-4372-a567-0e02b2c3d479";

const server = (s: GameState, msg: ServerMsg, at = 0): GameState => reduce(s, { kind: "server", msg, at });
const status = (s: GameState, paused: boolean, at = 0): GameState =>
  server(s, { ServiceStatus: { paused, since_ms: paused ? 1_700_000_000_000n : 0n } }, at);
const conn = (s: GameState, st: "connected" | "disconnected" | "connecting", at = 0): GameState =>
  reduce(s, { kind: "conn", status: st, at });
const move = (s: GameState, uci = "e2e4", at = 0): GameState => reduce(s, { kind: "localMove", uci, at });
const sent = (s: GameState): GameState => reduce(s, { kind: "moveSent" });
const stateMsg = (fen: string, turn: number, clocks = [300000, 300000]): ServerMsg => ({
  State: { game_id: GID, state: sb(fen, turn, clocks) },
});
const startState = (): ServerMsg => stateMsg(START_FEN, 0);
const pieceAt = (s: GameState, sq: string): string | null => s.position!.board[squareToIndex(sq)] ?? null;

function playing(): GameState {
  return server(initialState, {
    Matched: { game_id: GID, seat_idx: 0, opponent: "bob", start_state: sb(START_FEN, 0, [300000, 300000]) },
  });
}

describe("a move on a healthy connection", () => {
  it("is releasable at once, and never again once written", () => {
    let s = move(playing());
    expect(s.pendingMove).toMatchObject({ sent: false, held: false, busy: 0 });
    expect(releasable(s)).toBe(true);
    s = sent(s);
    expect(s.pendingMove?.sent).toBe(true);
    expect(releasable(s)).toBe(false);
  });
});

describe("a move made while the server is paused", () => {
  it("is shown but not sent, is released by a matching STATE and paused:false, and is sent once", () => {
    let s = status(playing(), true);
    s = move(s);
    expect(pieceAt(s, "e4")).toBe("P");
    expect(s.pendingMove).toMatchObject({ held: true, sent: false });
    expect(releasable(s)).toBe(false);
    // Restoration order: STATE, then paused:false.
    s = server(s, startState());
    expect(s.pendingMove).toMatchObject({ held: false, sent: false });
    expect(pieceAt(s, "e4")).toBe("P"); // still shown on top of the new STATE
    expect(releasable(s)).toBe(false); // still paused
    s = status(s, false);
    expect(releasable(s)).toBe(true);
    s = sent(s);
    expect(releasable(s)).toBe(false);
  });

  it("is discarded if the STATE has the same ply and side to move but another position", () => {
    // After a takeback the same ply recurs with a different board: a move that
    // already landed must not be applied a second time (PROTOCOL section 5, v1.4).
    let s = move(status(playing(), true));
    s = server(s, {
      State: {
        game_id: GID,
        state: sb("rnbqkbnr/pppppppp/8/8/8/8/PPPPPPPP/RNBQKBN1 w Qkq - 0 1", 0, [300000, 300000], { ply: 0 }),
      },
    });
    expect(s.pendingMove).toBeNull();
    expect(pieceAt(s, "e4")).toBeNull();
    expect(pieceAt(s, "e2")).toBe("P");
    expect(pieceAt(s, "h1")).toBeNull();
  });

  it("is discarded if the STATE shows the game moved on (a different ply)", () => {
    let s = move(status(playing(), true));
    s = server(s, stateMsg("rnbqkbnr/pppppppp/8/8/8/5N2/PPPPPPPP/RNBQKB1R b KQkq - 1 1", 1));
    expect(s.pendingMove).toBeNull();
    expect(pieceAt(s, "f3")).toBe("N");
    expect(pieceAt(s, "e4")).toBeNull();
  });

  it("is discarded if the STATE has a different ply, even for the same board", () => {
    let s = move(status(playing(), true));
    s = server(s, { State: { game_id: GID, state: sb(START_FEN, 0, [300000, 300000], { ply: 2 }) } });
    expect(s.pendingMove).toBeNull();
  });

  it("is discarded when the game ended", () => {
    let s = move(status(playing(), true));
    s = server(s, { GameEnd: { game_id: GID, result_vector: [1, 1], termination: 11, rating_delta: [0, 0] } });
    expect(s.pendingMove).toBeNull();
    expect(s.phase).toBe("game_over");
  });
});

describe("a move made while the connection is down", () => {
  it("is held, and a reconnect with no pause notice releases it on the matching STATE", () => {
    let s = conn(playing(), "disconnected");
    s = move(s);
    expect(s.pendingMove?.held).toBe(true);
    s = conn(s, "connected");
    expect(releasable(s)).toBe(false); // no STATE yet
    s = server(s, startState());
    expect(releasable(s)).toBe(true);
  });

  it("a held move stays held across a drop and is not sent while down", () => {
    let s = status(playing(), true);
    s = move(s);
    s = conn(s, "disconnected");
    expect(s.paused).toBe(false); // the status belonged to the connection
    s = conn(s, "connected");
    expect(releasable(s)).toBe(false);
  });
});

describe("a move written and then the connection drops with no reply", () => {
  it("is discarded and never resent; the reconnect's STATE is the truth", () => {
    let s = sent(move(playing()));
    s = conn(s, "disconnected");
    expect(s.pendingMove).toBeNull();
    expect(pieceAt(s, "e2")).toBe("P"); // the board shows the position before it
    expect(pieceAt(s, "e4")).toBeNull();
    s = conn(s, "connected");
    s = server(s, startState());
    expect(s.pendingMove).toBeNull();
    expect(releasable(s)).toBe(false);
  });
});

describe("MOVE_REJECTED{SERVER_BUSY}", () => {
  const busy: ServerMsg = { MoveRejected: { game_id: GID, ply_expected: 0, reason: Reason.ServerBusy } };

  it("puts the move in flight back to unsent, still shown, with no error", () => {
    let s = sent(move(playing()));
    s = server(s, busy);
    expect(s.pendingMove).toMatchObject({ sent: false, busy: 1, retryOk: false });
    expect(pieceAt(s, "e4")).toBe("P");
    expect(s.lastReject).toBeNull();
    expect(s.needsResync).toBe(false);
    expect(releasable(s)).toBe(false);
  });

  it("is released by the retry timer or by paused:false, not before", () => {
    let s = server(sent(move(playing())), busy);
    s = reduce(s, { kind: "moveRetry" });
    expect(releasable(s)).toBe(true);
    s = sent(s);
    expect(releasable(s)).toBe(false);
    // A second busy answer: back to unsent with a longer back-off.
    s = server(s, busy);
    expect(s.pendingMove).toMatchObject({ busy: 2, retryOk: false });
    // paused:true then paused:false releases it without the timer.
    s = status(status(s, true), false);
    expect(releasable(s)).toBe(true);
  });

  it("with no move in flight is ignored", () => {
    const s0 = playing();
    expect(server(s0, busy)).toBe(s0);
    const held = move(status(playing(), true)); // unsent: the busy answer is not for it
    expect(server(held, busy)).toBe(held);
  });
});

describe("any other reply for the move in flight discards it and asks for the STATE", () => {
  it("MOVE_REJECTED with another reason", () => {
    const s = server(sent(move(playing())), { MoveRejected: { game_id: GID, ply_expected: 0, reason: Reason.Illegal } });
    expect(s.pendingMove).toBeNull();
    expect(s.needsResync).toBe(true);
    expect(pieceAt(s, "e2")).toBe("P");
  });

  it("ERROR{INTERNAL} (move not confirmed)", () => {
    const s = server(sent(move(playing())), { Error: { code: ErrorCode.Internal, msg: "move not confirmed" } });
    expect(s.pendingMove).toBeNull();
    expect(s.needsResync).toBe(true);
    expect(s.error).toBeNull();
  });

  it("another ERROR also discards it", () => {
    const s = server(sent(move(playing())), { Error: { code: ErrorCode.RateLimited, msg: "slow" } });
    expect(s.pendingMove).toBeNull();
    expect(s.needsResync).toBe(true);
    expect(s.error).toBe(ErrorCode.RateLimited);
  });

  it("ERROR{SERVER_BUSY} is about a seek or a takeback, not the move", () => {
    const s0 = sent(move(playing()));
    const s = server(s0, { Error: { code: ErrorCode.ServerBusy, msg: "server busy" } });
    expect(s.pendingMove?.sent).toBe(true);
    expect(s.needsResync).toBe(false);
    expect(s.error).toBe(ErrorCode.ServerBusy);
  });

  it("a reject can not be for a move that was never written: the held move stays", () => {
    const s0 = move(status(playing(), true));
    const s = server(s0, { MoveRejected: { game_id: GID, ply_expected: 0, reason: Reason.Illegal } });
    expect(s.pendingMove).not.toBeNull();
  });
});

describe("clocks stand still while the server is paused or the connection is down", () => {
  const running = (): GameState => {
    // Black to move at ply 2 so a clock runs: seat 0 (us) to move, running_seat 0.
    let s = playing();
    s = server(s, { State: { game_id: GID, state: sb(START_FEN, 0, [300000, 290000], { ply: 2, running_seat: 0 }) } }, 1000);
    return s;
  };

  it("freeze at paused:true and resume from the same value at paused:false", () => {
    let s = running();
    expect(displayClocks(s, 6000)).toEqual([295000, 290000]);
    s = status(s, true, 6000);
    expect(displayClocks(s, 9000)).toEqual([295000, 290000]);
    expect(displayClocks(s, 60000)).toEqual([295000, 290000]);
    s = status(s, false, 60000);
    expect(displayClocks(s, 60000)).toEqual([295000, 290000]);
    expect(displayClocks(s, 62000)).toEqual([293000, 290000]);
  });

  it("a STATE during the pause sets the value but does not start counting", () => {
    let s = status(running(), true, 6000);
    s = server(s, { State: { game_id: GID, state: sb(START_FEN, 0, [294000, 290000], { ply: 2, running_seat: 0 }) } }, 8000);
    expect(displayClocks(s, 20000)).toEqual([294000, 290000]);
    s = status(s, false, 20000);
    expect(displayClocks(s, 21000)).toEqual([293000, 290000]);
  });

  it("freeze while the connection is down and resume on reconnect", () => {
    let s = conn(running(), "disconnected", 6000);
    expect(displayClocks(s, 30000)).toEqual([295000, 290000]);
    s = conn(s, "connected", 30000);
    expect(displayClocks(s, 31000)).toEqual([294000, 290000]);
  });

  it("a reconnect clears the pause status with the connection, so the clocks thaw", () => {
    let s = status(running(), true, 6000);
    s = conn(s, "disconnected", 7000);
    s = conn(s, "connected", 9000); // the pause status was dropped with the connection
    expect(s.frozenAt).toBeNull(); // a new connection that heard no pause: thawed
    expect(displayClocks(s, 10000)).toEqual([294000, 290000]);
  });
});

describe("review fixes (PR 4)", () => {
  const busyAt = (ply: number): ServerMsg => ({
    MoveRejected: { game_id: GID, ply_expected: ply, reason: Reason.ServerBusy },
  });

  it("a SERVER_BUSY for another ply is not for the move in flight", () => {
    const s0 = sent(move(playing()));
    expect(server(s0, busyAt(2))).toBe(s0);
  });

  it("a held move gets a STATE requested when the pause ends without one", () => {
    let s = move(status(playing(), true));
    s = status(s, false);
    expect(s.needsResync).toBe(true);
  });

  it("a move that was not held does not ask for a STATE when the pause ends", () => {
    let s = server(sent(move(playing())), busyAt(0));
    s = status(status(s, true), false);
    expect(s.needsResync).toBe(false);
  });

  it("a STATE that keeps the move leaves our clock stopped", () => {
    let s = move(status(playing(), true));
    s = server(s, { State: { game_id: GID, state: sb(START_FEN, 0, [300000, 290000], { ply: 0, running_seat: 0 }) } });
    expect(s.pendingMove).not.toBeNull();
    expect(s.clockRun).toBeNull();
  });

  it("the clock of a discarded move does not count the pause", () => {
    let s = server(playing(), { State: { game_id: GID, state: sb(START_FEN, 0, [300000, 290000], { ply: 0, running_seat: 0 }) } }, 1000);
    s = sent(move(s, "e2e4", 1000));
    s = status(s, true, 2000);
    s = status(s, false, 12000);
    s = server(s, { MoveRejected: { game_id: GID, ply_expected: 0, reason: Reason.Illegal } }, 12000);
    expect(displayClocks(s, 12000)[0]).toBeGreaterThan(290000);
  });

  it("an unwritten move counts as busy and is retried", () => {
    let s = reduce(move(playing()), { kind: "moveUnwritten" });
    expect(s.pendingMove).toMatchObject({ sent: false, busy: 1, retryOk: false });
    s = reduce(s, { kind: "moveRetry" });
    expect(releasable(s)).toBe(true);
  });
});

describe("a move made between the reconnect and its STATE", () => {
  it("is held, then released by the matching STATE", () => {
    let s = conn(conn(playing(), "disconnected"), "connected");
    s = move(s);
    expect(s.pendingMove?.held).toBe(true);
    expect(releasable(s)).toBe(false);
    s = server(s, startState());
    expect(s.pendingMove).not.toBeNull();
    expect(s.awaitingState).toBe(false);
    expect(releasable(s)).toBe(true);
  });

  it("is discarded when the STATE shows the same ply but a different position", () => {
    let s = move(conn(conn(playing(), "disconnected"), "connected"));
    s = server(s, stateMsg("rnbqkbnr/pppppppp/8/8/8/5N2/PPPPPPPP/RNBQKB1R b KQkq - 1 1", 1));
    expect(s.pendingMove).toBeNull();
  });
});
