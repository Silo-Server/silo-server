import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, renderHook, waitFor } from "@testing-library/react";
import {
  captureProfileRequestContext,
  getOrCreateDeviceId,
  setAccessToken,
  setProfileId,
} from "@/api/client";
import { v2Problem } from "@/api/v2/problems.test-support";
import { UNMOVED } from "@/lib/subtitlePosition";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { useSubtitlePlaceDraft } from "@/hooks/useSubtitlePlaceDraft";
import {
  profileSubtitleStore,
  saveSubtitleChange,
  subtitleDeviceChanges,
  SubtitleStillMovedError,
  useSubtitleAppearanceSetting,
} from "./subtitleAppearance";
import {
  createHarness,
  fakeSettingsServer as fakeServer,
  type StoredSettingRow,
} from "./settingsServer.test-support";

const v2Mock = vi.hoisted(() => vi.fn());
const toastError = vi.hoisted(() => vi.fn());
vi.mock("sonner", () => ({ toast: { error: toastError } }));
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;
const PLACE_KEY = SETTING_KEYS.PLAYER_SUBTITLE_PLACE;
const BATCH = "PUT /api/v2/settings/values/batch";

const fakeSettingsServer = (initial?: StoredSettingRow[], revision?: number) =>
  fakeServer(
    v2Mock,
    revision !== undefined && revision >= 40 ? [KEY, PLACE_KEY] : KEY,
    initial,
    revision,
  );

const XLARGE = { ...DEFAULT_SUBTITLE_APPEARANCE, fontSize: "xlarge" as const };

describe("useSubtitleAppearanceSetting", () => {
  beforeEach(() => {
    v2Mock.mockReset();
    toastError.mockReset();
    setAccessToken("account-token");
    setProfileId("profile-1");
  });

  afterEach(() => {
    setAccessToken(null);
    setProfileId(null);
  });

  it("clears this browser's row so a save from an older per-device build stops winning", async () => {
    const rows = fakeSettingsServer([
      {
        key: KEY,
        scope: "profile_device",
        profileId: "profile-1",
        deviceId: "device-1",
        value: { ...DEFAULT_SUBTITLE_APPEARANCE, fontSize: "small" },
      },
    ]);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleAppearanceSetting(), { wrapper });
    await waitFor(() => expect(result.current.appearance.fontSize).toBe("small"));

    await result.current.save(XLARGE);

    expect(rows).toEqual([expect.objectContaining({ scope: "profile", value: XLARGE })]);
    await waitFor(() => expect(result.current.appearance.fontSize).toBe("xlarge"));
  });

  const row = (scope: "profile" | "profile_device", value: unknown): StoredSettingRow => ({
    key: KEY,
    scope,
    profileId: "profile-1",
    ...(scope === "profile_device" ? { deviceId: "device-1" } : {}),
    value,
  });

  const placeRow = (value: unknown): StoredSettingRow => ({
    key: PLACE_KEY,
    scope: "profile_device",
    profileId: "profile-1",
    deviceId: "device-1",
    value,
  });

  /** Lets the server answer `operation` the given way, once. */
  const answerOnce = (operation: string, answer: () => Promise<unknown>) => {
    const serve = v2Mock.getMockImplementation()!;
    let answered = false;
    v2Mock.mockImplementation((asked: string, options: unknown) => {
      if (asked !== operation || answered) return serve(asked, options);
      answered = true;
      return answer();
    });
    return (options: unknown) => serve(operation, options);
  };
  const sentKeys = () => v2Mock.mock.calls.map(([, options]) => JSON.stringify(options ?? {}));

  async function openEditor(rows: StoredSettingRow[], revision: number) {
    const stored = fakeSettingsServer(rows, revision);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleAppearanceSetting(), { wrapper });
    await waitFor(() => expect(result.current.isReady).toBe(true));
    await waitFor(() => expect(result.current.canMove).toBe(revision >= 40));
    return { stored, result };
  }

  it("moves the text on this device alone, and a reset leaves nothing behind", async () => {
    const style = row("profile", { fontFamily: "Avenir Next", position: "top" });
    const { stored, result } = await openEditor([style], 40);
    await act(() => result.current.save({ place: { positionX: -6, positionY: 30 } }));
    expect(stored).toEqual([style, placeRow({ positionX: -6, positionY: 30 })]);
    await waitFor(() => expect(result.current.place).toEqual({ positionX: -6, positionY: 30 }));

    await act(() => result.current.save({ place: UNMOVED }));
    expect(stored).toEqual([style]);
  });

  it("stores a preset and clears this device's move and old style in one batch", async () => {
    const { stored, result } = await openEditor(
      [
        row("profile", { fontSize: "small" }),
        row("profile_device", { fontFamily: "Avenir Next" }),
        placeRow({ positionY: 30 }),
      ],
      40,
    );
    v2Mock.mockClear();
    await act(() => result.current.save({ position: "top", place: UNMOVED }));
    expect(stored).toEqual([row("profile", { fontFamily: "Avenir Next", position: "top" })]);
    expect(v2Mock.mock.calls.filter(([operation]) => /^(PUT|DELETE)/.test(operation))).toEqual([
      [BATCH, expect.anything()],
    ]);
  });

  it("stores nothing of a preset the server refuses", async () => {
    const rows = [row("profile", { position: "bottom" }), placeRow({ positionY: 30 })];
    const { stored, result } = await openEditor(rows, 40);
    answerOnce(BATCH, () => Promise.reject(v2Problem(422, "invalid", "Refused")));
    await expect(result.current.save({ position: "top", place: UNMOVED })).rejects.toThrow();
    expect(stored).toEqual(rows);
  });

  it("asks the server what it stored when the answer to a save is lost", async () => {
    const { stored, result } = await openEditor(
      [placeRow({ positionY: 30 }), row("profile", { fontSize: "small" })],
      40,
    );
    const change = { position: "top", place: UNMOVED } as const;
    const store = answerOnce(BATCH, async () => {
      store(v2Mock.mock.lastCall![1]);
      throw new TypeError("Failed to fetch");
    });
    await act(() => result.current.save(change));
    expect(stored).toEqual([row("profile", { fontSize: "small", position: "top" })]);

    answerOnce(BATCH, () => Promise.reject(new TypeError("Failed to fetch")));
    await expect(result.current.save({ position: "bottom", place: UNMOVED })).rejects.toThrow(
      TypeError,
    );
  });

  it("says so when a server without batches stores the preset but keeps the move", async () => {
    const move = placeRow({ positionY: 30 });
    const { stored, result } = await openEditor([move, row("profile", { fontSize: "small" })], 40);
    answerOnce(BATCH, () => Promise.reject(v2Problem(501, "unsupported", "No batches")));
    answerOnce("DELETE /api/v2/settings/values/{key}", () =>
      Promise.reject(v2Problem(500, "internal", "Failed")),
    );
    await act(() =>
      expect(result.current.save({ position: "top", place: UNMOVED })).rejects.toThrow(
        SubtitleStillMovedError,
      ),
    );
    expect(stored).toEqual([move, row("profile", { fontSize: "small", position: "top" })]);
    await waitFor(() => expect(result.current.appearance.position).toBe("top"));
    expect(result.current.place).toEqual({ positionY: 30 });
  });

  it("stays on what was saved when reading it back fails", async () => {
    const { result } = await openEditor([], 40);
    const serve = v2Mock.getMockImplementation()!;
    v2Mock.mockImplementation((operation: string, options: unknown) =>
      operation === "GET /api/v2/settings/values/effective"
        ? Promise.reject(new TypeError("Failed to fetch"))
        : serve(operation, options),
    );
    const reads = () =>
      v2Mock.mock.calls.filter(([operation]) => operation.endsWith("/values/effective")).length;
    const before = reads();
    await act(() => result.current.save({ place: { positionY: 45 } }));
    await waitFor(() => expect(reads()).toBeGreaterThan(before));
    await act(() => new Promise((resolve) => setTimeout(resolve)));
    expect(result.current.place).toEqual({ positionY: 45 });
  });

  it("keeps a preset working on a server without places, which never hears of one", async () => {
    const { stored, result } = await openEditor([row("profile", { fontSize: "small" })], 39);
    v2Mock.mockClear();
    await act(() => result.current.save({ position: "top", place: UNMOVED }));
    await act(() => result.current.save({ place: { positionY: 40 } }));
    expect(stored).toEqual([row("profile", { fontSize: "small", position: "top" })]);
    expect(sentKeys().join()).not.toContain(PLACE_KEY);
  });

  it("clears a device override that appeared after the page loaded", async () => {
    const { stored, result } = await openEditor([row("profile", { fontSize: "small" })], 40);
    stored.push(row("profile_device", { fontSize: "medium" }));
    await result.current.save({ textOpacity: 50 });
    expect(stored).toEqual([row("profile", { fontSize: "medium", textOpacity: 50 })]);
  });

  /** The player's moving text and its settings panel, open side by side. */
  async function openPlayer(rows: StoredSettingRow[]) {
    const stored = fakeSettingsServer(rows, 40);
    const { wrapper } = createHarness();
    const { result } = renderHook(
      () => {
        const player = useSubtitleAppearanceSetting();
        const panel = useSubtitleAppearanceSetting();
        const saved = { position: player.appearance.position, place: player.place };
        return { player: useSubtitlePlaceDraft(saved, player.save), panel };
      },
      { wrapper },
    );
    await waitFor(() => expect(result.current.panel.canMove).toBe(true));
    return { stored, result };
  }

  it("keeps a move still waiting when the style is reset", async () => {
    const { stored, result } = await openPlayer([row("profile", { fontSize: "small" })]);
    act(() => result.current.player.move({ positionY: 60 }));
    await act(() => result.current.panel.reset());
    await act(async () => result.current.player.flush());
    await waitFor(() => expect(stored).toEqual([placeRow({ positionY: 60 })]));
  });

  it("sends nothing to the profile switched to while a preset was being saved", async () => {
    const move = placeRow({ positionY: 30 });
    const { stored, result } = await openEditor([move], 40);
    answerOnce(BATCH, () => Promise.reject(v2Problem(501, "unsupported", "No batches")));
    const store = answerOnce("PUT /api/v2/settings/values/{key}", async () => {
      setProfileId("profile-2");
      return store(v2Mock.mock.lastCall![1]);
    });
    await act(() =>
      expect(result.current.save({ position: "top", place: UNMOVED })).rejects.toThrow(),
    );
    expect(stored).toEqual([move, row("profile", expect.objectContaining({ position: "top" }))]);
    const writes = v2Mock.mock.calls.filter(([operation]) => /^(PUT|DELETE)/.test(operation));
    expect(writes.map(([operation, options]) => [operation, options.profileContext])).toEqual([
      [BATCH, expect.objectContaining({ profileId: "profile-1" })],
      ["PUT /api/v2/settings/values/{key}", expect.objectContaining({ profileId: "profile-1" })],
    ]);
  });

  describe("while the server's capabilities are not known", () => {
    const CAPABILITIES = "GET /api/v2/settings/contract/capabilities";
    const move = placeRow({ positionY: 30 });

    /** The editor, with every capabilities read left to `answer`. */
    async function openUnknown(answer: () => Promise<unknown>, revision = 40) {
      const stored = fakeSettingsServer([move, row("profile", { fontSize: "small" })], revision);
      const serve = v2Mock.getMockImplementation()!;
      v2Mock.mockImplementation((operation: string, options: unknown) =>
        operation === CAPABILITIES ? answer() : serve(operation, options),
      );
      const { queryClient, wrapper } = createHarness();
      const { result } = renderHook(() => useSubtitleAppearanceSetting(), { wrapper });
      await waitFor(() => expect(result.current.isReady).toBe(true));
      const capabilities = () => serve(CAPABILITIES) as Promise<unknown>;
      return { stored, result, queryClient, capabilities };
    }
    const preset = { position: "top", place: UNMOVED } as const;
    const placeSends = () =>
      v2Mock.mock.calls.filter(
        ([operation, options]) =>
          /^(PUT|DELETE)/.test(operation) && JSON.stringify(options).includes(PLACE_KEY),
      );

    it.each([
      [40, [row("profile", { fontSize: "small", position: "top", textOpacity: 50 })], 1],
      [39, [move, row("profile", { fontSize: "small", position: "top", textOpacity: 50 })], 0],
    ])(
      "saves at once and leaves the move until revision %i answers",
      async (revision, end, sent) => {
        let answer!: (value: unknown) => void;
        const answered = new Promise((resolve) => (answer = resolve));
        const { stored, result, capabilities } = await openUnknown(() => answered, revision);
        void result.current.save(preset).catch(() => undefined);
        void result.current.save({ textOpacity: 50 }).catch(() => undefined);
        const style = { fontSize: "small", position: "top", textOpacity: 50 };
        await waitFor(() => expect(stored).toEqual([move, row("profile", style)]));
        expect(placeSends()).toHaveLength(0);

        await act(async () => answer(await capabilities()));
        await waitFor(() => expect(stored).toEqual(end));
        await act(() => new Promise((resolve) => setTimeout(resolve)));
        expect(placeSends()).toHaveLength(sent);
        expect(toastError).not.toHaveBeenCalled();
      },
    );

    it.each([
      ["the player", false],
      ["the device page", true],
    ])("keeps a move made in %s while the preset was being saved", async (_where, onPage) => {
      let answer!: (value: unknown) => void;
      const answered = new Promise((resolve) => (answer = resolve));
      const { stored, result, queryClient, capabilities } = await openUnknown(() => answered);
      let land!: () => void;
      const landing = new Promise<void>((resolve) => (land = resolve));
      const store = answerOnce("PUT /api/v2/settings/values/{key}", async () => {
        const options = v2Mock.mock.lastCall![1];
        await landing;
        return store(options);
      });
      const picked = result.current.save(preset);
      await waitFor(() =>
        expect(v2Mock).toHaveBeenCalledWith("PUT /api/v2/settings/values/{key}", expect.anything()),
      );
      await act(async () => answer(await capabilities()));
      await waitFor(() => expect(result.current.canMove).toBe(true));

      const newer = { place: { positionY: 60 } };
      const identity = { scope: "profile_device", deviceId: getOrCreateDeviceId() } as const;
      const moved = onPage
        ? saveSubtitleChange(
            queryClient,
            newer,
            subtitleDeviceChanges(newer, identity),
            profileSubtitleStore(queryClient, captureProfileRequestContext()!, identity),
          )
        : result.current.save(newer);
      if (onPage) await act(() => moved);
      await act(async () => {
        land();
        await picked;
        await moved;
      });
      // Saves go out in order, so this one follows whatever the preset left.
      await act(() => result.current.save({ textOpacity: 50 }));
      const style = { fontSize: "small", position: "top", textOpacity: 50 };
      expect(stored).toEqual([placeRow({ positionY: 60 }), row("profile", style)]);
      expect(result.current.place).toEqual({ positionY: 60 });
    });

    it("saves the preset and says the text may still be moved when they can't be read", async () => {
      const { stored, result } = await openUnknown(() =>
        Promise.reject(v2Problem(503, "unavailable", "Unavailable")),
      );
      await act(() => result.current.save(preset));
      expect(stored).toEqual([move, row("profile", { fontSize: "small", position: "top" })]);
      await waitFor(() => expect(toastError).toHaveBeenCalledTimes(1));
      expect(placeSends()).toHaveLength(0);
    });
  });
});
