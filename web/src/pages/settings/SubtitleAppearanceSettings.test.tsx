import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { createHarness, fakeSettingsServer } from "@/hooks/queries/settingsServer.test-support";
import {
  SETTING_DEFINITIONS,
  SETTING_KEYS,
  SETTINGS_API_VERSION,
  type SettingKey,
} from "@/lib/settingsContract";
import SubtitleAppearanceSettings from "./SubtitleAppearanceSettings";

// jsdom has neither, and the select calls both when it opens.
window.HTMLElement.prototype.scrollIntoView ??= () => {};
window.HTMLElement.prototype.hasPointerCapture ??= () => false;

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));

beforeEach(() => {
  setAccessToken("account-token");
  setProfileId("profile-1");
});

afterEach(() => {
  setAccessToken(null);
  setProfileId(null);
  v2Mock.mockReset();
});

it("discards unsaved brightness when the active profile changes with an identical baseline", async () => {
  fakeSettingsServer(v2Mock, SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS, [], 32);
  const { wrapper } = createHarness();
  const { rerender } = render(<SubtitleAppearanceSettings />, { wrapper });
  const hdr = await screen.findByRole("spinbutton", { name: "HDR brightness" });
  await waitFor(() => expect(hdr).toBeEnabled());
  fireEvent.change(hdr, { target: { value: "45" } });
  fireEvent.blur(hdr);
  expect(hdr).toHaveValue(45);
  expect(screen.getByRole("button", { name: "Save" })).toBeEnabled();

  setProfileId("profile-2");
  rerender(<SubtitleAppearanceSettings />);

  const newHdr = await screen.findByRole("spinbutton", { name: "HDR brightness" });
  await waitFor(() => expect(newHdr).toBeEnabled());
  expect(newHdr).toHaveValue(100);
  const save = screen.getByRole("button", { name: "Save" });
  expect(save).toBeDisabled();
  fireEvent.click(save);
  expect(v2Mock).not.toHaveBeenCalledWith("PUT /api/v2/settings/values/{key}", expect.anything());
});

/** Answers effective reads with `values` stored on the profile. */
function serveProfileValues(values: Record<string, string | null>, revision: number) {
  v2Mock.mockImplementation((operation: string, options?: { query?: { keys?: string[] } }) => {
    if (operation === "GET /api/v2/settings/contract/capabilities") {
      return Promise.resolve({
        api_version: SETTINGS_API_VERSION,
        manifest_revision: revision,
        contract_etag: "etag",
        supports_batched_effective: true,
      });
    }
    if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
    const items = (options?.query?.keys ?? [])
      .filter((key) => key in values)
      .map((key) => ({ key, value: values[key], source: "profile", definition_revision: 1 }));
    return Promise.resolve({ revision: 1, items });
  });
}

const LANGUAGE = SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE;
const FALLBACK = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;
const FALLBACK_LABEL = "Fallback subtitle language";
const requestedKeys = () =>
  v2Mock.mock.calls
    .filter(([operation]) => operation === "GET /api/v2/settings/values/effective")
    .flatMap(([, options]) => options.query.keys as string[]);

// A server rejects a whole settings read that names a key it doesn't define.
it.each([39, 40])(
  "asks for the fallback language only from revision 40 (server %i)",
  async (revision) => {
    serveProfileValues({ [LANGUAGE]: "nl", [FALLBACK]: "en" }, revision);
    const { wrapper } = createHarness();
    render(<SubtitleAppearanceSettings />, { wrapper });

    if (revision >= 40) {
      expect(
        await screen.findByLabelText(FALLBACK_LABEL, {}, { timeout: 10_000 }),
      ).toBeInTheDocument();
      return;
    }
    // The brightness controls enable once the capabilities have been read.
    await waitFor(() =>
      expect(requestedKeys()).toContain(SETTING_KEYS.PLAYBACK_SUBTITLE_BRIGHTNESS),
    );
    expect(requestedKeys()).not.toContain(FALLBACK);
    expect(screen.queryByLabelText(FALLBACK_LABEL)).not.toBeInTheDocument();
  },
);

// Playback ignores a fallback with no preferred language. Graying the control
// out must not lose the stored choice.
it("grays out the fallback language until a subtitle language is set, and keeps its value", async () => {
  const values: Record<string, string | null> = { [LANGUAGE]: null, [FALLBACK]: "en" };
  serveProfileValues(values, 40);
  const { queryClient, wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });

  const control = await screen.findByLabelText(FALLBACK_LABEL, {}, { timeout: 10_000 });
  expect(control).toBeDisabled();
  expect(control).toHaveTextContent("English");

  values[LANGUAGE] = "nl";
  await act(() => queryClient.invalidateQueries());
  await waitFor(() => expect(screen.getByLabelText(FALLBACK_LABEL)).toBeEnabled());
  expect(screen.getByLabelText(FALLBACK_LABEL)).toHaveTextContent("English");
  expect(v2Mock.mock.calls.filter(([operation]) => !operation.startsWith("GET "))).toEqual([]);
});

it("grays out both languages while subtitles are Off, and keeps their values", async () => {
  const mode = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
  const values: Record<string, string | null> = {
    [mode]: "off",
    [LANGUAGE]: "nl",
    [FALLBACK]: "en",
  };
  serveProfileValues(values, 40);
  const { queryClient, wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });

  await screen.findByLabelText(FALLBACK_LABEL, {}, { timeout: 10_000 });
  const rows = () =>
    ["Subtitle behavior", "Subtitle language", FALLBACK_LABEL, "Show forced subtitles"].map(
      (label) => screen.getByLabelText(label),
    );
  const isDisabled = () => rows().map((row) => (row as HTMLButtonElement).disabled);
  expect(isDisabled()).toEqual([false, true, true, false]);
  expect(rows()[1]).toHaveTextContent("Dutch");
  expect(rows()[2]).toHaveTextContent("English");
  const [behavior, language, fallback, forced] = rows();
  for (const [above, below] of [
    [behavior, language],
    [language, fallback],
    [fallback, forced],
  ]) {
    expect(above!.compareDocumentPosition(below!)).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  }

  values[mode] = "auto";
  await act(() => queryClient.invalidateQueries());
  await waitFor(() => expect(isDisabled()).toEqual([false, false, false, false]));
  expect(rows()[1]).toHaveTextContent("Dutch");
  expect(rows()[2]).toHaveTextContent("English");
  expect(v2Mock.mock.calls.filter(([operation]) => !operation.startsWith("GET "))).toEqual([]);
});

// Always on has nothing to choose by without a language, so it must never be
// saved alone, and a failure between two writes must not leave half the choice.
it("asks for a language before Always on and saves both in one write", async () => {
  const writes = () => v2Mock.mock.calls.filter(([operation]) => operation.startsWith("PUT "));
  v2Mock.mockImplementation((operation: string, options?: { query: { keys: SettingKey[] } }) =>
    Promise.resolve(
      operation === "GET /api/v2/settings/values/effective"
        ? {
            revision: 1,
            items: options!.query.keys.map((key) => ({
              key,
              value: SETTING_DEFINITIONS[key].defaultValue,
              // This browser overrides the behavior, so the save has to clear that too.
              source: key === SETTING_KEYS.PLAYBACK_SUBTITLE_MODE ? "profile_device" : "default",
              definition_revision: 1,
            })),
          }
        : { items: [] },
    ),
  );
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  const user = userEvent.setup();
  const pickAlwaysOn = async () => {
    await user.click(await screen.findByLabelText("Subtitle behavior", {}, { timeout: 10_000 }));
    await user.click(await screen.findByRole("option", { name: "Always on" }));
    return screen.findByRole("dialog", { name: "Choose a subtitle language" });
  };

  await pickAlwaysOn();
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  expect(writes()).toEqual([]);
  await waitFor(() => expect(screen.getByLabelText("Subtitle behavior")).toHaveFocus());

  const list = await pickAlwaysOn();
  expect(within(list).queryByRole("button", { name: "None" })).not.toBeInTheDocument();
  await user.click(within(list).getByRole("button", { name: "Dutch" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  expect(writes()).toEqual([
    [
      "PUT /api/v2/settings/values/batch",
      {
        body: {
          entries: [
            { key: SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, scope: "profile", value: "nl" },
            { key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, scope: "profile", value: "always" },
            { key: SETTING_KEYS.PLAYBACK_SUBTITLE_MODE, scope: "profile_device", delete: true },
          ],
        },
      },
    ],
  ]);
});

// This browser's own language says nothing for the profile's other devices.
it("asks when only this browser has a subtitle language", async () => {
  v2Mock.mockImplementation((operation: string, options?: { query: { keys: SettingKey[] } }) =>
    Promise.resolve(
      operation === "GET /api/v2/settings/values/effective"
        ? {
            revision: 1,
            items: options!.query.keys.map((key) => ({
              key,
              definition_revision: 1,
              ...(key === SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE
                ? { value: "en", source: "profile_device" }
                : { value: SETTING_DEFINITIONS[key].defaultValue, source: "default" }),
            })),
          }
        : { items: [] },
    ),
  );
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  const user = userEvent.setup();
  const behavior = await screen.findByLabelText("Subtitle behavior", {}, { timeout: 10_000 });
  await waitFor(() => expect(behavior).toBeEnabled());
  await user.click(behavior);
  await user.click(await screen.findByRole("option", { name: "Always on" }));
  expect(
    await screen.findByRole("dialog", { name: "Choose a subtitle language" }),
  ).toBeInTheDocument();
});

// An empty value while loading, or after a failed read, may hide a language.
it("says no language applies, but only once that is known", async () => {
  let answer: ((value: unknown) => void) | undefined;
  v2Mock.mockImplementation((operation: string, options?: { query: { keys: SettingKey[] } }) =>
    operation === "GET /api/v2/settings/values/effective"
      ? new Promise((resolve) => {
          answer = () =>
            resolve({
              revision: 1,
              items: options!.query.keys.map((key) => ({
                key,
                value: SETTING_DEFINITIONS[key].defaultValue,
                source: "default",
                definition_revision: 1,
              })),
            });
        })
      : Promise.resolve({ items: [] }),
  );
  const { wrapper, queryClient } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  const note = /Choose a preferred subtitle language/;
  const language = await screen.findByLabelText("Subtitle language", {}, { timeout: 10_000 });
  await waitFor(() => expect(answer).toBeDefined());
  expect(screen.queryByText(note)).not.toBeInTheDocument();
  answer!(undefined);
  // The behavior is Auto here, and the note belongs to the language control.
  await waitFor(() => expect(language).toHaveAccessibleDescription(note));

  v2Mock.mockRejectedValue(new TypeError("Failed to fetch"));
  await queryClient.invalidateQueries();
  await waitFor(() => expect(screen.queryByText(note)).not.toBeInTheDocument());
});

// The language can have been cleared since the last read that worked.
it("asks when the settings couldn't be read again", async () => {
  v2Mock.mockImplementation((operation: string, options?: { query: { keys: SettingKey[] } }) =>
    Promise.resolve(
      operation === "GET /api/v2/settings/values/effective"
        ? {
            revision: 1,
            items: options!.query.keys.map((key) => ({
              key,
              definition_revision: 1,
              source: "profile",
              value:
                key === SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE
                  ? "nl"
                  : SETTING_DEFINITIONS[key].defaultValue,
            })),
          }
        : { items: [] },
    ),
  );
  const { wrapper, queryClient } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  const behavior = await screen.findByLabelText("Subtitle behavior", {}, { timeout: 10_000 });
  await waitFor(() => expect(behavior).toBeEnabled());
  v2Mock.mockRejectedValue(new TypeError("Failed to fetch"));
  await queryClient.invalidateQueries();

  const user = userEvent.setup();
  await user.click(behavior);
  await user.click(await screen.findByRole("option", { name: "Always on" }));
  expect(
    await screen.findByRole("dialog", { name: "Choose a subtitle language" }),
  ).toBeInTheDocument();
});

// Off uses no language, so nothing is missing, but Always on still needs one.
it("says nothing about the language in Off, and keeps Off when the list is closed", async () => {
  v2Mock.mockImplementation((operation: string, options?: { query: { keys: SettingKey[] } }) =>
    Promise.resolve(
      operation === "GET /api/v2/settings/values/effective"
        ? {
            revision: 1,
            items: options!.query.keys.map((key) => ({
              key,
              value:
                key === SETTING_KEYS.PLAYBACK_SUBTITLE_MODE
                  ? "off"
                  : SETTING_DEFINITIONS[key].defaultValue,
              source: "profile",
              definition_revision: 1,
            })),
          }
        : { items: [] },
    ),
  );
  const { wrapper } = createHarness();
  render(<SubtitleAppearanceSettings />, { wrapper });
  const user = userEvent.setup();
  const behavior = await screen.findByLabelText("Subtitle behavior", {}, { timeout: 10_000 });
  await waitFor(() => expect(behavior).toHaveTextContent("Off"));
  expect(screen.queryByText(/Choose a preferred subtitle language/)).not.toBeInTheDocument();

  await user.click(behavior);
  await user.click(await screen.findByRole("option", { name: "Always on" }));
  await screen.findByRole("dialog", { name: "Choose a subtitle language" });
  await user.keyboard("{Escape}");
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  expect(behavior).toHaveTextContent("Off");
  expect(v2Mock.mock.calls.every(([operation]) => operation.startsWith("GET "))).toBe(true);
});
