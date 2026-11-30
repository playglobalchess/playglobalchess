// @vitest-environment node
//
// GS-8 stage 1 acceptance (§5): "a restart of the game server in the e2e
// environment leaves every live game playable". A real e2e-server on the real
// DynamoDB event store (DynamoDB Local), two real GameSocket clients, a game in
// progress, then the server process is KILLED (SIGKILL: no graceful shutdown)
// and started again over the same store. The clients reconnect on their own,
// as a player's open tab does; each must get its game back at the same ply, and
// the game must go on.
//
// SKIPPED unless the server binary exists AND DYNAMODB_LOCAL_ENDPOINT is set
// (CI's web-e2e job runs DynamoDB Local); MemStore cannot survive a restart.

import { afterAll, describe, expect, it } from "vitest";
import { spawn, type ChildProcess } from "node:child_process";
import { existsSync } from "node:fs";
import { GameSocket } from "../src/net/GameSocket";
import { Status, type ServerMsg } from "../src/codec/messages";
import { DEV_POOL, DEV_TIME_CONTROL } from "../src/devConfig";

const SERVER_BIN = process.env.PGC_E2E_SERVER ?? "../../services/game-server/bin/e2e-server";
const DYNAMO = process.env.DYNAMODB_LOCAL_ENDPOINT ?? "";
const HOST = "127.0.0.1";
const PORT = Number(process.env.PGC_E2E_RESTART_PORT ?? 7792);
const WS_URL = `ws://${HOST}:${PORT}/ws`;

const binResolved = existsSync(SERVER_BIN) ? SERVER_BIN : new URL(SERVER_BIN, import.meta.url).pathname;
const d = existsSync(binResolved) && DYNAMO !== "" ? describe : describe.skip;

let server: ChildProcess | null = null;

function startServer(): Promise<void> {
  return new Promise((resolve, reject) => {
    const proc = spawn(binResolved, ["-addr", `${HOST}:${PORT}`, "-path", "/ws", "-dynamodb", DYNAMO], {
      stdio: ["ignore", "pipe", "pipe"],
    });
    server = proc;
    const timer = setTimeout(() => reject(new Error("server did not become ready in 15s")), 15_000);
    proc.stdout?.on("data", (buf: Buffer) => {
      if (buf.toString().includes("listening")) {
        clearTimeout(timer);
        resolve();
      }
    });
    proc.stderr?.on("data", (buf: Buffer) => process.stderr.write(`[e2e-server] ${buf}`));
    proc.on("error", reject);
  });
}

/** SIGKILL the server and wait for the process to be gone. */
function killServer(): Promise<void> {
  return new Promise((resolve) => {
    const proc = server;
    if (!proc || proc.exitCode !== null) return resolve();
    proc.once("exit", () => resolve());
    proc.kill("SIGKILL");
  });
}

class Client {
  private readonly sock: GameSocket;
  readonly inbox: ServerMsg[] = [];
  private readonly consumed = new Set<number>();
  constructor(token: string) {
    // A short backoff so the reconnect after the restart is quick.
    this.sock = new GameSocket({ url: WS_URL, token, backoffMs: 100, onServerMsg: (m) => this.inbox.push(m) });
  }
  connect(): void {
    this.sock.connect();
  }
  seek(): void {
    this.sock.seek(DEV_POOL, DEV_TIME_CONTROL, false);
  }
  move(gameId: string, ply: number, uci: string): void {
    this.sock.move(gameId, ply, uci);
  }
  close(): void {
    this.sock.close();
  }
  async waitFor<T extends ServerMsg>(pred: (m: ServerMsg) => m is T, ms = 8000): Promise<T> {
    const deadline = Date.now() + ms;
    for (;;) {
      for (let i = 0; i < this.inbox.length; i++) {
        if (this.consumed.has(i)) continue;
        const m = this.inbox[i]!;
        if (pred(m)) {
          this.consumed.add(i);
          return m;
        }
      }
      if (Date.now() > deadline) throw new Error("timed out waiting for a server message");
      await new Promise((r) => setTimeout(r, 20));
    }
  }
}

const isMatched = (m: ServerMsg): m is Extract<ServerMsg, { Matched: unknown }> => "Matched" in m;
const isMoveAccepted = (m: ServerMsg): m is Extract<ServerMsg, { MoveAccepted: unknown }> => "MoveAccepted" in m;
const isState = (m: ServerMsg): m is Extract<ServerMsg, { State: unknown }> => "State" in m;
const isError = (m: ServerMsg): m is Extract<ServerMsg, { Error: unknown }> => "Error" in m;

d("restart e2e (GS-8 stage 1: a killed server keeps every live game)", () => {
  afterAll(async () => {
    await killServer();
  });

  it("kills the server mid-game; both players get the game back and play on", async () => {
    await startServer();
    // Unique users: DynamoDB Local may hold games from an earlier run.
    const run = Date.now().toString(36);
    const a = new Client(`ra-${run}`);
    const b = new Client(`rb-${run}`);
    a.connect();
    b.connect();
    a.seek();
    await new Promise((r) => setTimeout(r, 50));
    b.seek();
    const am = await a.waitFor(isMatched);
    const bm = await b.waitFor(isMatched);
    const gameId = am.Matched.game_id;
    expect(bm.Matched.game_id).toBe(gameId);
    const white = am.Matched.seat_idx === 0 ? a : b;
    const black = white === a ? b : a;

    white.move(gameId, 1, "e2e4");
    await white.waitFor(isMoveAccepted);
    await black.waitFor(isMoveAccepted);
    black.move(gameId, 2, "e7e5");
    await white.waitFor(isMoveAccepted);
    await black.waitFor(isMoveAccepted);

    // The process dies with the game live, then comes back over the same store.
    await killServer();
    await startServer();

    // Each tab reconnects by itself and the server restores the game from the
    // live-game index: STATE at ply 2, still live, the right seat, e7e5 last.
    for (const [c, seat] of [
      [white, 0],
      [black, 1],
    ] as const) {
      const s = await c.waitFor(
        (m): m is Extract<ServerMsg, { State: unknown }> => isState(m) && m.State.game_id === gameId,
        15_000,
      );
      expect(s.State.state.ply).toBe(2);
      expect(s.State.state.status).toBe(Status.Live);
      expect(s.State.state.you_seat).toBe(seat);
      expect(s.State.state.last_move_uci).toBe("e7e5");
    }

    // And the game goes on: a move after the restart reaches both seats.
    white.move(gameId, 3, "g1f3");
    const wa = await white.waitFor(isMoveAccepted);
    const ba = await black.waitFor(isMoveAccepted);
    expect(wa.MoveAccepted.ply).toBe(3);
    expect(ba.MoveAccepted.uci).toBe("g1f3");

    expect(white.inbox.some(isError)).toBe(false);
    expect(black.inbox.some(isError)).toBe(false);
    white.close();
    black.close();
  }, 60_000);
});
