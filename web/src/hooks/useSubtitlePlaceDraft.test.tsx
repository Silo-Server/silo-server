import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import {
  DEFAULT_SUBTITLE_PLACE,
  moveSubtitlePlace,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";
import { useSubtitlePlaceDraft } from "./useSubtitlePlaceDraft";

const toastError = vi.hoisted(() => vi.fn());
vi.mock("sonner", () => ({ toast: { error: toastError } }));

const SAVED: SubtitlePlace = { position: "top" };

interface Request {
  place: Partial<SubtitlePlace>;
  resolve: () => void;
  reject: (error: Error) => void;
}

function setup() {
  const requests: Request[] = [];
  const save = vi.fn(
    (place: Partial<SubtitlePlace>) =>
      new Promise<void>((resolve, reject) => requests.push({ place, resolve, reject })),
  );
  const hook = renderHook(() => useSubtitlePlaceDraft(SAVED, save));
  const move = (y: number) => act(() => hook.result.current.move(moveSubtitlePlace(SAVED, 0, y)));
  const rest = () => act(() => vi.advanceTimersByTimeAsync(400));
  return { ...hook, save, requests, move, rest };
}

/** Refuses a save and lets the refusal settle. */
const fail = (request: Request) =>
  act(async () => {
    request.reject(new Error("offline"));
    await vi.advanceTimersByTimeAsync(0);
  });

describe("useSubtitlePlaceDraft", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    toastError.mockReset();
    // A new session, so no draft of an earlier test is shared.
    setAccessToken("account-token");
    setProfileId("profile-1");
  });
  afterEach(() => {
    vi.useRealTimers();
    setAccessToken(null);
    setProfileId(null);
  });

  it("shows every step and saves once, when the text rests", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    move(11);
    move(12);
    expect(result.current.place.positionY).toBe(12);
    expect(requests).toHaveLength(0);
    await rest();
    expect(requests.map((r) => r.place.positionY)).toEqual([12]);
  });

  it("holds the next save until the one in flight settles", async () => {
    const { requests, move, rest } = setup();
    move(10);
    await rest();
    move(20);
    await rest();
    move(30);
    await rest();
    expect(requests).toHaveLength(1);
    await act(async () => requests[0]!.resolve());
    expect(requests.map((r) => r.place.positionY)).toEqual([10, 30]);
  });

  it("returns to the saved place and says so when the latest save fails", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    await rest();
    await fail(requests[0]!);
    expect(result.current.place).toEqual(SAVED);
    expect(toastError).toHaveBeenCalledTimes(1);
  });

  it("keeps newer steps when an older save fails", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    await rest();
    move(20);
    await fail(requests[0]!);
    expect(result.current.place.positionY).toBe(20);
    expect(toastError).not.toHaveBeenCalled();
    await rest();
    expect(requests.map((r) => r.place.positionY)).toEqual([10, 20]);
  });

  it("writes the preset older apps draw only on a reset, even one followed by a move", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    await rest();
    expect(requests[0]!.place).not.toHaveProperty("position");
    act(() => result.current.move(DEFAULT_SUBTITLE_PLACE));
    act(() => result.current.move(moveSubtitlePlace(result.current.place, 0, 20)));
    await act(async () => requests[0]!.resolve());
    await rest();
    expect(requests[1]!.place).toEqual({ position: "bottom", positionY: 20 });
  });

  it("still writes that preset when the reset itself was refused", async () => {
    const { requests, move, rest, result } = setup();
    act(() => result.current.move(DEFAULT_SUBTITLE_PLACE));
    await rest();
    move(20);
    await fail(requests[0]!);
    await rest();
    expect(requests[1]!.place).toEqual({ position: "bottom", positionY: 20 });
  });

  it("shows one move in every open editor, and saves it once", async () => {
    const { requests, move } = setup();
    const other = renderHook(() => useSubtitlePlaceDraft(SAVED, vi.fn()));
    move(10);
    expect(other.result.current.place.positionY).toBe(10);
    act(() => other.result.current.flush());
    expect(requests).toHaveLength(1);
  });

  it("sends a move again when the closing page has just failed its save", async () => {
    const { save, requests, move, rest } = setup();
    move(10);
    await rest();
    await act(async () => requests[0]!.reject(new Error("Failed to fetch")));
    window.dispatchEvent(new Event("pagehide"));
    expect(save).toHaveBeenLastCalledWith(
      expect.objectContaining({ positionY: 10 }),
      expect.anything(),
      true,
    );
  });

  it("saves at once when the editor goes away", () => {
    const { requests, move, unmount } = setup();
    move(10);
    unmount();
    expect(requests.map((r) => r.place.positionY)).toEqual([10]);
  });
});
