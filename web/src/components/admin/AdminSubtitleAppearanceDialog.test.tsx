import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { AdminDeviceSetting } from "@/hooks/queries/admin/users";
import type { SubtitleChange } from "@/hooks/queries/subtitleAppearance";
import { SETTINGS_API_VERSION } from "@/lib/settingsContract";
import { AdminSubtitleAppearanceDialog } from "./AdminSubtitleAppearanceDialog";

// The settings contract as the connected server answers it.
vi.mock("@/hooks/queries/settingValues", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/settingValues")>()),
  useSettingsCapabilities: () => ({
    data: {
      api_version: SETTINGS_API_VERSION,
      manifest_revision: 40,
      supports_batched_effective: true,
    },
  }),
}));

afterEach(cleanup);

const setting: AdminDeviceSetting = {
  user_id: 1,
  profile_id: "profile-a",
  device_id: "device-a",
  device_name: "Chrome on Linux",
  device_platform: "web",
  key: "playback.subtitle_appearance",
  value: JSON.stringify({ fontSize: "medium", fontFamily: "sans-serif" }),
  updated_at: "2026-11-18T00:00:00Z",
};

function deferred() {
  let resolve!: () => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<void>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  // The dialog owns the failure; keep an unfixed dialog that ignores the
  // promise from surfacing an unhandled rejection instead of a failed assertion.
  promise.catch(() => undefined);
  return { promise, resolve, reject };
}

function renderDialog(
  onSave: (s: AdminDeviceSetting, change: SubtitleChange) => Promise<unknown>,
  onReset = vi.fn(),
  inherited?: string,
  value = setting.value,
  place: unknown = null,
) {
  return render(
    <AdminSubtitleAppearanceDialog
      setting={{ ...setting, value }}
      isOverride
      place={place}
      onClose={vi.fn()}
      onSave={onSave}
      onReset={onReset}
      inherited={inherited}
    />,
  );
}

const radio = (name: string) => screen.getByRole("radio", { name: new RegExp(`^${name}$`) });
const savedValue = (onSave: ReturnType<typeof vi.fn>, call: number) =>
  onSave.mock.calls[call]?.[1] as SubtitleChange;

it("keeps a newer change when an earlier save fails", async () => {
  const first = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  renderDialog(onSave);

  fireEvent.click(radio("Large"));
  fireEvent.click(radio("Monospace"));
  await act(async () => first.reject(new Error("offline")));

  expect(radio("Medium")).toHaveAttribute("aria-checked", "true");
  expect(radio("Monospace")).toHaveAttribute("aria-checked", "true");
  expect(onSave).toHaveBeenCalledTimes(2);
  expect(savedValue(onSave, 1)).toMatchObject({ fontSize: "medium", fontFamily: "monospace" });
});

it("doesn't join a save still in flight from an earlier sign-in", async () => {
  setProfileId("admin-profile");
  setAccessToken("first-session");
  const first = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  const { unmount } = renderDialog(onSave);

  fireEvent.click(radio("Large"));
  unmount();
  setAccessToken("second-session");
  renderDialog(onSave);

  expect(radio("Medium")).toHaveAttribute("aria-checked", "true");
  fireEvent.click(radio("Monospace"));
  expect(onSave).toHaveBeenCalledTimes(2);
  expect(savedValue(onSave, 1)).toMatchObject({ fontSize: "medium", fontFamily: "monospace" });
  await act(async () => first.resolve());
});

// A save already sent could reach the server after Reset's DELETE and write
// the override back, so the reset goes out once that save has settled,
// whichever way it settles (#4545).
it.each([
  ["succeeds", (first: ReturnType<typeof deferred>) => first.resolve()],
  ["fails", (first: ReturnType<typeof deferred>) => first.reject(new Error("rejected"))],
])("sends the reset after a save already in flight %s", async (_case, settle) => {
  const first = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  const onReset = vi.fn();
  renderDialog(onSave, onReset);

  fireEvent.click(radio("Large"));
  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  expect(onSave).toHaveBeenCalledTimes(1);
  expect(onReset).not.toHaveBeenCalled();

  await act(async () => settle(first));
  expect(onReset).toHaveBeenCalledTimes(1);
});

describe("moving the text", () => {
  const style = JSON.stringify({ fontFamily: "Avenir Next" });
  const place = { positionY: 30 };
  const up = () => fireEvent.click(screen.getByRole("button", { name: "Move up" }));

  beforeEach(() => void vi.useFakeTimers());
  afterEach(() => void vi.useRealTimers());

  it("starts from where a preset is drawn, not from a guess", async () => {
    // Lines 60 high, 30 below the top of a preview 200 high: 79 of 100.
    vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(200);
    vi.spyOn(HTMLElement.prototype, "clientWidth", "get").mockReturnValue(356);
    vi.spyOn(HTMLElement.prototype, "offsetTop", "get").mockReturnValue(30);
    vi.spyOn(HTMLElement.prototype, "offsetHeight", "get").mockReturnValue(60);
    const onSave = vi.fn().mockResolvedValue(undefined);
    renderDialog(onSave, undefined, undefined, JSON.stringify({ position: "top" }));
    fireEvent.click(screen.getByRole("button", { name: "Move down" }));
    await act(() => vi.advanceTimersByTimeAsync(400));
    expect(savedValue(onSave, 0)).toEqual({ place: { positionY: 78 } });
    vi.restoreAllMocks();
  });

  it("saves the place once, when the text rests, and leaves the style alone", async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    renderDialog(onSave, undefined, undefined, style, place);
    up();
    up();
    up();
    expect(onSave).not.toHaveBeenCalled();
    await act(() => vi.advanceTimersByTimeAsync(400));
    expect(onSave).toHaveBeenCalledTimes(1);
    expect(savedValue(onSave, 0)).toEqual({ place: { positionY: 33 } });
  });

  it("saves at once when the editor closes", () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    const { unmount } = renderDialog(onSave, undefined, undefined, style, place);
    up();
    unmount();
    expect(onSave).toHaveBeenCalledTimes(1);
    expect(savedValue(onSave, 0)).toEqual({ place: { positionY: 31 } });
  });

  it("saves a preset and the end of the move together, the current preset too", () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    renderDialog(onSave, undefined, undefined, style, place);
    for (const preset of ["Bottom", "Lower Third", "Top"]) {
      expect(radio(preset)).toHaveAttribute("aria-checked", "false");
    }
    fireEvent.click(radio("Bottom"));
    expect(savedValue(onSave, 0)).toEqual({
      fontFamily: "Avenir Next",
      position: "bottom",
      place: {},
    });
    expect(radio("Bottom")).toHaveAttribute("aria-checked", "true");
  });

  it("keeps the place when the style's override is reset", async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    const onReset = vi.fn();
    renderDialog(onSave, onReset, undefined, style, place);
    up();
    fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
    await act(() => vi.advanceTimersByTimeAsync(400));
    expect(onReset).toHaveBeenCalledTimes(1);
    expect(savedValue(onSave, 0)).toEqual({ place: { positionY: 31 } });
  });
});
