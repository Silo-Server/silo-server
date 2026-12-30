import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { UNMOVED } from "@/lib/subtitlePosition";
import { useSubtitlePlaceDraft, type SubtitlePosition } from "./useSubtitlePlaceDraft";

const toastError = vi.hoisted(() => vi.fn());
vi.mock("sonner", () => ({ toast: { error: toastError } }));

const SAVED: SubtitlePosition = { position: "top", place: {} };

interface Request {
  change: Partial<SubtitlePosition>;
  resolve: () => void;
  reject: (error: Error) => void;
}

function setup() {
  const requests: Request[] = [];
  const save = vi.fn(
    (change: Partial<SubtitlePosition>) =>
      new Promise<void>((resolve, reject) => requests.push({ change, resolve, reject })),
  );
  const hook = renderHook(() => useSubtitlePlaceDraft(SAVED, save));
  const move = (y: number) => act(() => hook.result.current.move({ positionY: y }));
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
    expect(requests.map((r) => r.change.place?.positionY)).toEqual([12]);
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
    expect(requests.map((r) => r.change.place?.positionY)).toEqual([10, 30]);
  });

  it("returns to the saved place and says so when the latest save fails", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    await rest();
    await fail(requests[0]!);
    expect(result.current.place).toEqual({});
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
    expect(requests.map((r) => r.change.place?.positionY)).toEqual([10, 20]);
  });

  it("sends a preset at once with the move it takes back, in place of a waiting one", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    act(() => result.current.pickPreset("bottom"));
    expect(result.current).toMatchObject({ position: "bottom", place: UNMOVED });
    await act(async () => requests[0]!.resolve());
    await rest();
    expect(requests.map((r) => r.change)).toEqual([{ position: "bottom", place: UNMOVED }]);
  });

  it("clears the move for the preset the text was moved from", () => {
    const { result, requests } = setup();
    act(() => result.current.pickPreset("top"));
    expect(requests[0]!.change).toEqual({ position: "top", place: UNMOVED });
  });

  it("sends a preset after the move in flight, then a newer move after the preset", async () => {
    const { result, requests, move, rest } = setup();
    move(10);
    await rest();
    act(() => result.current.pickPreset("bottom"));
    expect(requests).toHaveLength(1);
    await act(async () => requests[0]!.resolve());
    expect(requests[1]!.change).toEqual({ position: "bottom", place: UNMOVED });
    move(20);
    await rest();
    await act(async () => requests[1]!.resolve());
    expect(requests[2]!.change).toEqual({ place: { positionY: 20 } });
  });

  it("still sends a refused preset with the move made after it", async () => {
    const { requests, move, rest, result } = setup();
    act(() => result.current.pickPreset("bottom"));
    move(20);
    await fail(requests[0]!);
    await rest();
    expect(requests[1]!.change).toEqual({ position: "bottom", place: { positionY: 20 } });
  });

  it("does not send a failed preset again once the style was reset", async () => {
    const { result, requests, move, rest } = setup();
    act(() => result.current.pickPreset("bottom"));
    move(20);
    act(() => result.current.discardPreset());
    await fail(requests[0]!);
    await rest();
    expect(requests[1]!.change).toEqual({ place: { positionY: 20 } });
  });

  it("leaves the text's place alone for a track that follows only the preset", () => {
    const { result, requests } = setup();
    act(() => result.current.pickPreset("bottom", { keepPlace: true }));
    expect(requests[0]!.change).toEqual({ position: "bottom" });
  });

  it("shows one move in every open editor, and saves it once", async () => {
    const { requests, move } = setup();
    const other = renderHook(() => useSubtitlePlaceDraft(SAVED, vi.fn()));
    move(10);
    expect(other.result.current.place.positionY).toBe(10);
    act(() => other.result.current.flush());
    expect(requests).toHaveLength(1);
  });

  it("saves at once when the editor goes away", () => {
    const { requests, move, unmount } = setup();
    move(10);
    unmount();
    expect(requests.map((r) => r.change.place?.positionY)).toEqual([10]);
  });
});
