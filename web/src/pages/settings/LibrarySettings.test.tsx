import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { createHarness } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS, SETTINGS_API_VERSION, SETTINGS_REVISION } from "@/lib/settingsContract";
import LibrarySettings from "./LibrarySettings";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));
// The page copies these into state in effects, so each must keep its identity.
const libraries = vi.hoisted(() => ({
  available: { data: [{ id: 7, name: "Shows", type: "series" }], isLoading: false },
  display: { disabledLibraryIDs: [], libraryOrder: [], isLoading: false },
}));
vi.mock("@/hooks/queries/libraries", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/libraries")>()),
  useAvailableUserLibraries: () => libraries.available,
  useLibraryDisplayPreferences: () => libraries.display,
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" }, isLoading: false }),
}));

afterEach(() => v2Mock.mockReset());

const CAPABILITIES = {
  api_version: SETTINGS_API_VERSION,
  manifest_revision: SETTINGS_REVISION,
  contract_etag: "etag",
  supports_batched_effective: true,
};

function deferred() {
  let resolve!: (value: unknown) => void;
  const promise = new Promise<unknown>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

// The page reads the fallback only once the server's capabilities are known, so
// a reset can land before that read answers. It must clear the fallback anyway,
// and an answer from before the reset must not bring it back.
it.each([
  { name: "confirmed" },
  { name: "applied, but its answer is lost", isAnswerLost: true },
  { name: "confirmed, but reading the settings again fails", isRereadFailing: true },
])("resets a library whose fallback is still loading ($name)", async (outcome) => {
  const fallback = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;
  const capabilities = deferred();
  const staleFallback = deferred();
  let isReset = false;
  let fallbackReads = 0;
  const item = (key: string, value: string | null) => ({
    key,
    value,
    source: isReset ? "default" : "profile_library",
    definition_revision: 1,
  });
  v2Mock.mockImplementation((operation: string, options?: { query?: { keys?: string[] } }) => {
    if (operation === "GET /api/v2/settings/contract/capabilities") return capabilities.promise;
    if (operation === "DELETE /api/v2/library-playback-prefs/{library_id}") {
      isReset = true;
      return outcome.isAnswerLost
        ? Promise.reject(new TypeError("network"))
        : Promise.resolve(undefined);
    }
    if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
    if (isReset && outcome.isRereadFailing) return Promise.reject(new TypeError("network"));
    const keys = options?.query?.keys ?? [];
    const items = [];
    if (keys.includes(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE)) {
      items.push(item(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, isReset ? null : "nl"));
    }
    if (keys.includes(fallback)) {
      fallbackReads += 1;
      if (!isReset) return staleFallback.promise;
      items.push(item(fallback, null));
    }
    return Promise.resolve({ revision: 1, items });
  });
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });

  fireEvent.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  const reset = await screen.findByRole("button", { name: "Reset to profile defaults" });
  expect(screen.getByText("Custom")).toBeInTheDocument();
  capabilities.resolve(CAPABILITIES);
  await waitFor(() => expect(fallbackReads).toBeGreaterThan(0));
  fireEvent.click(reset);
  await waitFor(() =>
    expect(v2Mock).toHaveBeenCalledWith("DELETE /api/v2/library-playback-prefs/{library_id}", {
      path: { library_id: "7" },
    }),
  );
  staleFallback.resolve({
    revision: 1,
    items: [{ key: fallback, value: "en", source: "profile_library", definition_revision: 1 }],
  });

  await waitFor(() => expect(screen.queryByText("Custom")).toBeNull());
  expect(screen.queryByText(/Fallback subtitles/)).toBeNull();
});

// During a rolling upgrade, a server without the fallback setting can answer the
// reset and leave the fallback stored. The page must go on showing it.
it("keeps showing a fallback that the reset left stored", async () => {
  let readsAfterReset = 0;
  let isReset = false;
  v2Mock.mockImplementation((operation: string) => {
    if (operation === "GET /api/v2/settings/contract/capabilities") {
      return Promise.resolve(CAPABILITIES);
    }
    if (operation === "DELETE /api/v2/library-playback-prefs/{library_id}") isReset = true;
    if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
    if (isReset) readsAfterReset += 1;
    const key = SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE;
    const items = [{ key, value: "en", source: "profile_library", definition_revision: 1 }];
    return Promise.resolve({ revision: 1, items });
  });
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });

  fireEvent.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  fireEvent.click(await screen.findByRole("button", { name: "Reset to profile defaults" }));

  // The editor closes once the reset and the read after it are done.
  await screen.findByRole("button", { name: "Edit playback overrides" });
  expect(readsAfterReset).toBeGreaterThan(0);
  expect(screen.getByText("Custom")).toBeInTheDocument();
});

// The language can come from the profile, so the library's own row alone
// doesn't say whether a fallback would be used.
it.each([
  { name: "inherits one", language: "nl", source: "profile", isUsable: true },
  {
    name: "inherits one, but the profile's own settings can't be read",
    language: "nl",
    source: "profile",
    isProfileUnreadable: true,
    isUsable: true,
  },
  { name: "has none anywhere", language: null, source: "default", isUsable: false },
  { name: "turns it off", language: null, source: "profile_library", isUsable: false },
])("enables the fallback only where a subtitle language applies: $name", async (tc) => {
  v2Mock.mockImplementation(
    (operation: string, options?: { query?: { library_ids?: string[] } }) => {
      if (operation === "GET /api/v2/settings/contract/capabilities") {
        return Promise.resolve(CAPABILITIES);
      }
      if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
      const forLibrary = !!options?.query?.library_ids?.length;
      if (!forLibrary && tc.isProfileUnreadable) return Promise.reject(new TypeError("network"));
      const language = {
        key: SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
        value: forLibrary || tc.source !== "profile_library" ? tc.language : "nl",
        source: forLibrary || tc.source !== "profile_library" ? tc.source : "profile",
        definition_revision: 1,
      };
      const fallback = {
        key: SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE,
        value: "en",
        source: "profile_library",
        definition_revision: 1,
      };
      return Promise.resolve({ revision: 1, items: [language, fallback] });
    },
  );
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });

  fireEvent.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  const control = await screen.findByLabelText("Fallback subtitle language");
  expect(control).toHaveTextContent("English");
  if (tc.isUsable) expect(control).toBeEnabled();
  else expect(control).toBeDisabled();
  expect(screen.getByRole("button", { name: "Reset to profile defaults" })).toBeEnabled();
});

// What counts is the behavior this library gets, not the profile's.
it.each([
  { name: "Off, inherited", library: undefined, profile: "off", isUsable: false },
  { name: "Auto here, Off for the profile", library: "auto", profile: "off", isUsable: true },
  { name: "Off here, Auto for the profile", library: "off", profile: "auto", isUsable: false },
  { name: "not known", library: undefined, profile: undefined, isUsable: true },
  {
    name: "known only for the profile",
    library: undefined,
    profile: "off",
    isLibraryUnread: true,
    isUsable: true,
  },
])("enables a library's subtitle languages by its behavior: $name", async (tc) => {
  v2Mock.mockImplementation(
    (operation: string, options?: { query?: { keys?: string[]; library_ids?: string[] } }) => {
      if (operation === "GET /api/v2/settings/contract/capabilities") {
        return Promise.resolve(CAPABILITIES);
      }
      if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
      const forLibrary = !!options?.query?.library_ids?.length;
      const mode = (forLibrary ? tc.library : undefined) ?? tc.profile;
      const item = (key: string, value: unknown, source = "profile") => ({
        key,
        value,
        source,
        definition_revision: 1,
      });
      const items = [
        item(SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE, "nl"),
        item(SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE, null),
        ...(mode && !(forLibrary && tc.isLibraryUnread)
          ? [
              item(
                SETTING_KEYS.PLAYBACK_SUBTITLE_MODE,
                mode,
                forLibrary && tc.library ? "profile_library" : "profile",
              ),
            ]
          : []),
      ];
      return Promise.resolve({
        revision: 1,
        items: items.filter(({ key }) => options?.query?.keys?.includes(key)),
      });
    },
  );
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });

  fireEvent.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  const fallback = await screen.findByLabelText("Fallback subtitle language");
  const language = screen.getByLabelText("Subtitle language");
  expect(language).toHaveTextContent("Dutch Profile default");
  expect(fallback).toHaveTextContent("None Profile default");
  for (const control of [language, fallback]) {
    if (tc.isUsable) expect(control).toBeEnabled();
    else expect(control).toBeDisabled();
  }
  expect(screen.getByLabelText("Subtitle behavior")).toBeEnabled();
  expect(screen.getByLabelText("Forced subtitles")).toBeEnabled();
});

it("offers the profile's value beside a library's own, and keeps them apart when typing", async () => {
  const mode = SETTING_KEYS.PLAYBACK_SUBTITLE_MODE;
  const inherited = (key: string) => ({
    value: key === SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES ? true : null,
    source: "default",
  });
  v2Mock.mockImplementation(
    (operation: string, options?: { query?: { keys?: string[]; library_ids?: string[] } }) => {
      if (operation === "GET /api/v2/settings/contract/capabilities") {
        return Promise.resolve(CAPABILITIES);
      }
      if (operation !== "GET /api/v2/settings/values/effective") return Promise.resolve(undefined);
      const own = options?.query?.library_ids?.length
        ? { value: "off", source: "profile_library" }
        : { value: "auto", source: "profile" };
      const items = (options?.query?.keys ?? []).map((key) => ({
        key,
        definition_revision: 1,
        ...(key === mode ? own : inherited(key)),
      }));
      return Promise.resolve({ revision: 1, items });
    },
  );
  // jsdom has none, and an open list needs it.
  Element.prototype.scrollIntoView = vi.fn();
  const { wrapper } = createHarness();
  render(<LibrarySettings />, { wrapper });

  fireEvent.click(await screen.findByRole("button", { name: "Edit playback overrides" }));
  await screen.findByLabelText("Fallback subtitle language");
  const controls = screen.getAllByRole("combobox");
  expect(controls.map((control) => (control as HTMLButtonElement).labels[0]?.textContent)).toEqual([
    "Spoken language",
    "Subtitle behavior",
    "Subtitle language",
    "Fallback subtitle language",
    "Forced subtitles",
  ]);
  const behavior = controls[1]!;
  expect(behavior).toHaveTextContent(/^Off$/);
  expect(controls[0]).toHaveTextContent("Original language Profile default");
  expect(controls[4]).toHaveTextContent("On Profile default");

  fireEvent.keyDown(behavior, { key: "Enter" });
  expect((await screen.findAllByRole("option")).map((option) => option.textContent)).toEqual([
    "Auto Profile default",
    "Auto",
    "Always on",
    "Off",
  ]);
  fireEvent.keyDown(screen.getByRole("listbox"), { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("listbox")).toBeNull());

  fireEvent.keyDown(behavior, { key: "a" });
  await waitFor(() =>
    expect(v2Mock).toHaveBeenCalledWith(
      "PUT /api/v2/settings/values/{key}",
      expect.objectContaining({ body: expect.objectContaining({ value: "auto" }) }),
    ),
  );
});
