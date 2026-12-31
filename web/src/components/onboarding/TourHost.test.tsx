import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";
import type { OnboardingFlow } from "@/api/v2/onboarding";
import { v2Problem } from "@/api/v2/problems.test-support";
import { createHarness } from "@/hooks/queries/settingsServer.test-support";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { TourHost } from "./TourHost";

const v2Mock = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: v2Mock,
}));
vi.mock("@/hooks/useAuth", () => {
  const auth = {
    // Signed in before the language was cleared in Settings.
    profile: { id: "profile-1", subtitle_mode: "auto", subtitle_language: "nl" },
    selectProfile: () => {},
  };
  return { useAuth: () => auth, useOptionalAuth: () => auth };
});

const flow = {
  tour_id: "tour",
  steps: [
    {
      id: "subtitles",
      kind: "setting_choice",
      title: "Subtitles",
      setting: {
        target: "profile_field",
        key: "subtitle_mode",
        control: "select",
        default: "auto",
        options: [
          { value: "auto", label: "Only for foreign audio" },
          { value: "always", label: "Always on" },
        ],
      },
    },
  ],
} as unknown as OnboardingFlow;

/** What the profile holds on the server. */
let stored: Record<string, string> | null;
let saves: (() => Promise<unknown>)[];
/** Holds reads of the stored settings open until it resolves. */
let readHeld: Promise<void> | undefined;
const writes = () => v2Mock.mock.calls.filter(([operation]) => operation.startsWith("PATCH "));

beforeEach(() => {
  stored = {};
  saves = [];
  readHeld = undefined;
  v2Mock.mockReset();
  v2Mock.mockImplementation((operation: string) => {
    if (operation === "GET /api/v2/settings/values") {
      if (!stored) return Promise.reject(v2Problem(503, "unavailable", "Unavailable"));
      const items = Object.entries(stored).map(([key, value]) => ({ key, value, is_set: true }));
      return Promise.resolve(readHeld).then(() => ({ items }));
    }
    if (operation.startsWith("PATCH ")) return saves.shift()!();
    return Promise.resolve({ items: [] });
  });
});

function renderTour({ wrapper: Wrapper } = createHarness()) {
  render(
    <Wrapper>
      <MemoryRouter>
        <TourHost flow={flow} onDone={() => {}} />
      </MemoryRouter>
    </Wrapper>,
  );
  return userEvent.setup();
}

/** The option drawn as selected; the list is hidden from queries behind the dialog. */
const selected = () => document.querySelector("button.bg-secondary.font-medium")?.textContent;

async function pickAlwaysOn(user: ReturnType<typeof userEvent.setup>) {
  const option = await screen.findByRole("button", { name: "Always on" });
  await waitFor(() => expect(option).toBeEnabled());
  await user.click(option);
}

// A new profile usually has no language, so Always on saved alone here would
// start it off with no subtitles at all.
it("asks for a language before Always on and saves both in one request", async () => {
  const user = renderTour();
  const list = () => screen.findByRole("dialog", { name: "Choose a subtitle language" });

  await pickAlwaysOn(user);
  await list();
  await user.keyboard("{Escape}");
  await waitFor(() =>
    expect(screen.queryByText("Choose a subtitle language")).not.toBeInTheDocument(),
  );
  // Escape closed the list, not the tour behind it, and nothing was saved.
  expect(screen.getByRole("button", { name: "Always on" })).toBeInTheDocument();
  expect(v2Mock.mock.calls.every(([operation]) => operation.startsWith("GET "))).toBe(true);

  saves = [
    () => Promise.reject(v2Problem(500, "internal_error", "Failed")),
    () => {
      stored = {
        [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]: "nl",
        [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]: "always",
      };
      return Promise.resolve({
        id: "profile-1",
        subtitle_mode: "always",
        subtitle_language: "nl",
        allowed_library_ids: [],
      });
    },
  ];
  await pickAlwaysOn(user);
  const dutch = within(await list()).getByRole("button", { name: "Dutch" });
  await user.click(dutch);
  await waitFor(() => expect(writes()).toHaveLength(1));
  // The failed save leaves the list open to try again, over the stored choice.
  await waitFor(() => expect(dutch).toBeEnabled());
  await waitFor(() => expect(selected()).toBe("Only for foreign audio"));
  await user.click(dutch);
  await waitFor(() =>
    expect(screen.queryByText("Choose a subtitle language")).not.toBeInTheDocument(),
  );
  const both = { subtitle_language: "nl", subtitle_mode: "always" };
  expect(writes().map(([, options]) => options.body)).toEqual([both, both]);
  expect(selected()).toBe("Always on");
  expect(screen.queryByText(/Choose a preferred subtitle language/)).not.toBeInTheDocument();
});

// The signed-in profile can predate a language chosen in Settings.
it("doesn't ask when settings already hold a language", async () => {
  stored = { [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]: "nl" };
  saves = [() => new Promise(() => {})];
  const user = renderTour();
  await pickAlwaysOn(user);
  await waitFor(() => expect(writes()).toHaveLength(1));
  expect(writes()[0]![1].body).toEqual({ subtitle_mode: "always" });
  expect(screen.queryByText("Choose a subtitle language")).not.toBeInTheDocument();
});

// Putting the old choice back here would hide a change that did save.
it("shows what the server kept when a save lands but its answer is lost", async () => {
  saves = [
    () => {
      stored = {
        [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]: "nl",
        [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]: "always",
      };
      return Promise.reject(new TypeError("Failed to fetch"));
    },
  ];
  const user = renderTour();
  await pickAlwaysOn(user);
  await user.click(await screen.findByRole("button", { name: "Dutch" }));
  await waitFor(() => expect(writes()).toHaveLength(1));
  await waitFor(() => expect(screen.getByRole("button", { name: "Dutch" })).toBeEnabled());
  await user.keyboard("{Escape}");
  await screen.findByRole("button", { name: "Always on" });
  expect(selected()).toBe("Always on");
  expect(screen.queryByText(/Choose a preferred subtitle language/)).not.toBeInTheDocument();
});

// The signed-in profile's own language can be out of date.
it("asks when the stored language can't be read", async () => {
  stored = null;
  const user = renderTour();
  await pickAlwaysOn(user);
  expect(
    await screen.findByRole("dialog", { name: "Choose a subtitle language" }),
  ).toBeInTheDocument();
  expect(writes()).toEqual([]);
});

// A replayed tour can start from a language that was cleared in Settings since.
it("holds Always on until an outdated answer has been read again", async () => {
  stored = { [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]: "nl" };
  const harness = createHarness();
  renderTour(harness);
  const always = () => screen.findByRole("button", { name: "Always on" });
  await waitFor(async () => expect(await always()).toBeEnabled());
  cleanup();

  stored = {};
  await harness.queryClient.invalidateQueries();
  const user = renderTour(harness);
  expect(await always()).toBeDisabled();
  await pickAlwaysOn(user);
  expect(
    await screen.findByRole("dialog", { name: "Choose a subtitle language" }),
  ).toBeInTheDocument();
  expect(writes()).toEqual([]);
});

it("ignores the selected Always on while its language is read again", async () => {
  stored = {
    [SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]: "nl",
    [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]: "always",
  };
  const harness = createHarness();
  const user = renderTour(harness);
  await waitFor(() => expect(selected()).toBe("Always on"));

  stored = { [SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]: "always" };
  let finishRead = () => {};
  readHeld = new Promise((resolve) => (finishRead = resolve));
  const reread = harness.queryClient.invalidateQueries();
  await user.click(screen.getByRole("button", { name: "Always on" }));
  expect(writes()).toEqual([]);
  finishRead();
  await reread;
  await screen.findByText(/Choose a preferred subtitle language/);
  await user.click(screen.getByRole("button", { name: "Always on" }));
  expect(
    await screen.findByRole("dialog", { name: "Choose a subtitle language" }),
  ).toBeInTheDocument();
});
