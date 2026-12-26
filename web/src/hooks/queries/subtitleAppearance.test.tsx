import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, renderHook, waitFor } from "@testing-library/react";
import { setAccessToken, setProfileId } from "@/api/client";
import { DEFAULT_SUBTITLE_PLACE, moveSubtitlePlace } from "@/lib/subtitlePosition";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { useSubtitlePlaceDraft } from "@/hooks/useSubtitlePlaceDraft";
import { useSubtitleAppearanceSetting } from "./subtitleAppearance";
import {
  createHarness,
  fakeSettingsServer as fakeServer,
  type StoredSettingRow,
} from "./settingsServer.test-support";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async () => {
  const actual = await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request");
  return { ...actual, v2: v2Mock };
});

const KEY = SETTING_KEYS.PLAYBACK_SUBTITLE_APPEARANCE;

const fakeSettingsServer = (initial?: StoredSettingRow[], revision?: number) =>
  fakeServer(v2Mock, KEY, initial, revision);

const BOTTOM = { position: "bottom" } as const;
const XLARGE = { ...DEFAULT_SUBTITLE_APPEARANCE, fontSize: "xlarge" as const };

describe("useSubtitleAppearanceSetting", () => {
  beforeEach(() => {
    v2Mock.mockReset();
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

  async function openEditor(rows: StoredSettingRow[], revision: number) {
    const stored = fakeSettingsServer(rows, revision);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleAppearanceSetting(), { wrapper });
    await waitFor(() => expect(result.current.isReady).toBe(true));
    await waitFor(() => expect(result.current.canMove).toBe(revision >= 40));
    return { stored, result };
  }

  it("moves the text without touching the rest of the stored style", async () => {
    // A font only an Apple device can name, which this app can't show.
    const style = { fontFamily: "Avenir Next", fontSize: "small" };
    const { stored, result } = await openEditor([row("profile", style)], 40);

    await result.current.save(moveSubtitlePlace(BOTTOM, -6, 30));
    expect(stored).toEqual([
      row("profile", { ...style, position: "bottom", positionX: -6, positionY: 30 }),
    ]);

    await result.current.save(DEFAULT_SUBTITLE_PLACE);
    expect(JSON.parse(JSON.stringify(stored[0]!.value))).toEqual({ ...style, position: "bottom" });
  });

  it("keeps a place saved elsewhere when another field changes", async () => {
    const { stored, result } = await openEditor([row("profile", { fontSize: "small" })], 40);
    stored[0] = row("profile", { fontSize: "small", position: "top", positionY: 80 });
    await result.current.save({ fontSize: "xlarge" });
    expect(stored[0]!.value).toMatchObject({ fontSize: "xlarge", position: "top", positionY: 80 });
  });

  it("never sends a free position to an older server", async () => {
    const { stored, result } = await openEditor([row("profile", { fontSize: "small" })], 39);
    await result.current.save({ fontSize: "large", ...moveSubtitlePlace(BOTTOM, 5, 40) });
    expect(stored[0]!.value).not.toHaveProperty("positionX");
    expect(stored[0]!.value).not.toHaveProperty("positionY");
  });

  it("keeps a stored free position while the server's revision is unknown", async () => {
    const stored = fakeSettingsServer([row("profile", { positionX: -6, positionY: 30 })]);
    const { wrapper } = createHarness();
    const { result } = renderHook(() => useSubtitleAppearanceSetting(), { wrapper });
    await waitFor(() => expect(result.current.isReady).toBe(true));
    expect(result.current.canMove).toBe(false);
    await result.current.save({ fontSize: "large" });
    expect(stored[0]!.value).toEqual({ positionX: -6, positionY: 30, fontSize: "large" });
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
        return { player: useSubtitlePlaceDraft(player.appearance, player.save), panel };
      },
      { wrapper },
    );
    await waitFor(() => expect(result.current.panel.canMove).toBe(true));
    return { stored, result };
  }

  it("does not bring back a move still waiting when the appearance is reset", async () => {
    const { stored, result } = await openPlayer([]);
    act(() => result.current.player.move(moveSubtitlePlace(BOTTOM, 0, 30)));
    act(() => result.current.player.flush());
    act(() => result.current.player.move(moveSubtitlePlace(BOTTOM, 0, 60)));
    act(() => result.current.player.flush());
    await act(() => result.current.panel.reset());
    await act(async () => result.current.player.flush());
    await waitFor(() => expect(stored).toEqual([]));
  });

  it("sends a move at once when the page closes, even one whose save is still reading", async () => {
    const { result } = await openPlayer([row("profile", { fontFamily: "Avenir Next" })]);
    const answer = v2Mock.getMockImplementation()!;
    // Nothing the closing page asks for comes back.
    v2Mock.mockImplementation((operation: string, options: unknown) =>
      operation.startsWith("GET ") ? new Promise(() => undefined) : answer(operation, options),
    );
    act(() => result.current.player.move(moveSubtitlePlace(BOTTOM, 0, 60)));
    act(() => result.current.player.flush());
    await act(async () => void window.dispatchEvent(new Event("pagehide")));
    expect(v2Mock).toHaveBeenCalledWith(
      "PUT /api/v2/settings/values/{key}",
      expect.objectContaining({
        keepalive: true,
        body: { value: { fontFamily: "Avenir Next", positionY: 60 } },
      }),
    );
  });
});
