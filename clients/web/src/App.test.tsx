// @vitest-environment jsdom
//
// App-level tests (fake socket, JSON identity codec as in useGame.test.tsx).

import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("./codec/seam", () => {
  const enc = new TextEncoder();
  const dec = new TextDecoder();
  // u64 fields (STATE.server_t, PONG) are bigint; JSON needs them tagged.
  const toJson = (msg: unknown) =>
    JSON.stringify(msg, (_k, v: unknown) => (typeof v === "bigint" ? { $big: v.toString() } : v));
  const fromJson = (s: string): unknown =>
    JSON.parse(s, (_k, v: unknown) =>
      v != null && typeof v === "object" && "$big" in v ? BigInt((v as { $big: string }).$big) : v,
    );
  return {
    encode: (msg: unknown) => enc.encode(toJson(msg)),
    decode: (bytes: Uint8Array) => fromJson(dec.decode(bytes)),
    encodeServerFrame: (msg: unknown) => enc.encode(toJson(msg)),
    decodeClientFrame: (bytes: Uint8Array) => fromJson(dec.decode(bytes)),
    codecProtocolVersion: () => 1,
  };
});

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { App } from "./App";
import { ErrorCode, type ServerMsg } from "./codec/messages";
import type { SocketLike } from "./net/GameSocket";

const enc = new TextEncoder();

class FakeSocket implements SocketLike {
  binaryType = "blob";
  onopen: (() => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: ((err: unknown) => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  send(): void {}
  close(): void {
    this.onclose?.();
  }
  push(msg: ServerMsg): void {
    this.onmessage?.({ data: enc.encode(JSON.stringify(msg)).buffer });
  }
}

let root: Root | null = null;
let container: HTMLElement | null = null;
afterEach(() => {
  act(() => root?.unmount());
  root = null;
});

function setInput(el: HTMLInputElement, value: string): void {
  const set = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!;
  set.call(el, value);
  el.dispatchEvent(new Event("input", { bubbles: true }));
}

describe("App", () => {
  it("#109: a rejected token stops retrying, says so, and returns to the token form", () => {
    vi.useFakeTimers();
    const fakes: FakeSocket[] = [];
    const factory = (): SocketLike => {
      const f = new FakeSocket();
      fakes.push(f);
      return f;
    };
    container = document.createElement("div");
    root = createRoot(container);
    act(() => {
      root!.render(<App factory={factory} />);
    });
    act(() => setInput(container!.querySelector("input")!, "bad-token"));
    act(() => container!.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(fakes.length).toBe(1);

    act(() => {
      fakes[0]!.onopen?.();
      fakes[0]!.push({ Error: { code: ErrorCode.Unauthenticated, msg: "authentication failed" } });
    });
    expect(container.querySelector('[role="alert"]')?.textContent).toContain("token was rejected");
    act(() => vi.advanceTimersByTime(60_000));
    expect(fakes.length).toBe(1); // no reconnect

    const btn = [...container.querySelectorAll("button")].find((b) => b.textContent === "Enter a new token")!;
    act(() => btn.click());
    expect(container.querySelector("input")).not.toBeNull(); // back at the token form
    vi.useRealTimers();
  });
});
