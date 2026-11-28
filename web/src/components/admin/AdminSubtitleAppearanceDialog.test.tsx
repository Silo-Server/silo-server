import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { AdminDeviceSetting } from "@/hooks/queries/admin/users";
import { DEFAULT_SUBTITLE_APPEARANCE, parseSubtitleAppearance } from "@/lib/subtitleAppearance";
import { AdminSubtitleAppearanceDialog } from "./AdminSubtitleAppearanceDialog";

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
  onSave: (s: AdminDeviceSetting, value: string) => Promise<unknown>,
  onReset = vi.fn(),
  inherited?: string,
) {
  return render(
    <AdminSubtitleAppearanceDialog
      setting={setting}
      isOverride
      onClose={vi.fn()}
      onSave={onSave}
      onReset={onReset}
      inherited={inherited}
    />,
  );
}

const radio = (name: string) => screen.getByRole("radio", { name: new RegExp(`^${name}$`) });
const savedValue = (onSave: ReturnType<typeof vi.fn>, call: number) =>
  JSON.parse(String(onSave.mock.calls[call]?.[1])) as Record<string, unknown>;

it("drops a rejected change so the next save doesn't store it", async () => {
  const failed = deferred();
  const onSave = vi.fn().mockReturnValueOnce(failed.promise).mockResolvedValue(undefined);
  renderDialog(onSave);

  fireEvent.click(radio("Large"));
  expect(radio("Large")).toHaveAttribute("aria-checked", "true");
  await act(async () => failed.reject(new Error("offline")));

  expect(radio("Medium")).toHaveAttribute("aria-checked", "true");
  expect(screen.getByText("Changes saved automatically")).toBeInTheDocument();

  fireEvent.click(radio("Monospace"));
  expect(savedValue(onSave, 1)).toMatchObject({ fontSize: "medium", fontFamily: "monospace" });
});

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

it("doesn't send a queued change after the override is reset", async () => {
  const first = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  const onReset = vi.fn();
  renderDialog(onSave, onReset);

  fireEvent.click(radio("Large"));
  fireEvent.click(radio("Monospace"));
  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  await act(async () => first.resolve());

  expect(onReset).toHaveBeenCalledTimes(1);
  expect(onSave).toHaveBeenCalledTimes(1);
});

it("doesn't send a queued change after the editor closes", async () => {
  const first = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  const { unmount } = renderDialog(onSave);

  fireEvent.click(radio("Large"));
  fireEvent.click(radio("Monospace"));
  unmount();
  await act(async () => first.resolve());

  expect(onSave).toHaveBeenCalledTimes(1);
});

it("reopens on the change still saving and sends the next one after it", async () => {
  const first = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  const { unmount } = renderDialog(onSave);

  fireEvent.click(radio("Large"));
  unmount();
  // The device list hasn't refreshed yet, so the reopened editor gets the old row.
  renderDialog(onSave);

  expect(radio("Large")).toHaveAttribute("aria-checked", "true");
  fireEvent.click(radio("Monospace"));
  expect(onSave).toHaveBeenCalledTimes(1);
  await act(async () => first.resolve());

  expect(onSave).toHaveBeenCalledTimes(2);
  expect(savedValue(onSave, 1)).toMatchObject({ fontSize: "large", fontFamily: "monospace" });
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

// An editor reopened while a reset waits is behind it: its edit goes out only
// after the clear settles, built on the cleared value, so the reset can't
// delete it and the old override doesn't come back with it (#4545 review).
it("sends an edit made after a reset once the clear settles", async () => {
  const first = deferred();
  const cleared = deferred();
  const onSave = vi.fn().mockReturnValueOnce(first.promise).mockResolvedValue(undefined);
  const onReset = vi.fn(() => cleared.promise);
  const { unmount } = renderDialog(onSave, onReset);

  fireEvent.click(radio("Large"));
  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  unmount();
  renderDialog(onSave, onReset);
  fireEvent.click(radio("Monospace"));

  await act(async () => first.resolve());
  expect(onReset).toHaveBeenCalledTimes(1);
  expect(onSave).toHaveBeenCalledTimes(1);

  await act(async () => cleared.resolve());
  expect(onSave).toHaveBeenCalledTimes(2);
  expect(savedValue(onSave, 1)).toEqual({
    ...DEFAULT_SUBTITLE_APPEARANCE,
    fontFamily: "monospace",
  });
});

// After a reset the device inherits the profile's appearance, so an edit
// queued behind the reset changes only its own field and keeps the rest of
// what is inherited (#4545 review).
it("builds an edit made after a reset on the value the device inherits", async () => {
  const inherited = JSON.stringify({ fontSize: "small", fontFamily: "serif" });
  const cleared = deferred();
  const onSave = vi.fn().mockResolvedValue(undefined);
  const onReset = vi.fn(() => cleared.promise);
  const { unmount } = renderDialog(onSave, onReset, inherited);

  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  unmount();
  renderDialog(onSave, onReset, inherited);
  fireEvent.click(radio("Large"));
  await act(async () => cleared.resolve());

  expect(onSave).toHaveBeenCalledTimes(1);
  expect(savedValue(onSave, 0)).toEqual({
    ...parseSubtitleAppearance(inherited),
    fontSize: "large",
  });
});

// A reset that fails leaves the stored value unknown, so an edit queued
// behind it is dropped rather than sent on the pre-reset override.
it("drops an edit queued behind a reset that fails", async () => {
  const cleared = deferred();
  const onSave = vi.fn().mockResolvedValue(undefined);
  const onReset = vi.fn(() => cleared.promise);
  const { unmount } = renderDialog(onSave, onReset);

  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  unmount();
  renderDialog(onSave, onReset);
  fireEvent.click(radio("Large"));
  await act(async () => cleared.reject(new Error("rejected")));

  expect(onSave).not.toHaveBeenCalled();
});

// A second reset requested while the first is in flight owns the edits made
// after it, so the first reset failing doesn't drop them (#4545 review).
it("keeps an edit made after a second reset when the first reset fails", async () => {
  const firstReset = deferred();
  const secondReset = deferred();
  const onSave = vi.fn().mockResolvedValue(undefined);
  const onReset = vi
    .fn()
    .mockReturnValueOnce(firstReset.promise)
    .mockReturnValueOnce(secondReset.promise);
  const { unmount } = renderDialog(onSave, onReset);

  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  unmount();
  renderDialog(onSave, onReset);
  fireEvent.click(screen.getByRole("button", { name: "Reset override" }));
  fireEvent.click(radio("Large"));

  await act(async () => firstReset.reject(new Error("rejected")));
  expect(onReset).toHaveBeenCalledTimes(2);
  expect(onSave).not.toHaveBeenCalled();

  await act(async () => secondReset.resolve());
  expect(onSave).toHaveBeenCalledTimes(1);
  expect(savedValue(onSave, 0)).toEqual({ ...DEFAULT_SUBTITLE_APPEARANCE, fontSize: "large" });
});
