import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import type { Library } from "@/api/types";
import { useUpdateServerSettings } from "@/hooks/queries/admin/settings";
import { englishText } from "@/i18n";
import { WATCH_COMPANION_CAPABILITY_KEY } from "@/player/companion/useWatchCompanion";

import { AdvancedFields } from "./LibraryFormSections";
import { useLibraryForm } from "./useLibraryForm";

const mocks = vi.hoisted(() => ({ mutate: vi.fn(), v2: vi.fn() }));

vi.mock("@/hooks/queries/admin/libraries", () => ({
  useCreateLibrary: () => ({ mutate: mocks.mutate, isPending: false }),
  useUpdateLibrary: () => ({ mutateAsync: mocks.mutate, isPending: false }),
  useSetLibraryProviders: () => ({ mutate: vi.fn(), isPending: false }),
  useLibraryProviders: () => ({ data: { levels: {} } }),
  useLibraryProviderDefaults: () => ({ data: { levels: {} }, isLoading: false }),
  useLibraryRealtimeMonitoring: () => ({ data: { libraries: [] } }),
}));
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));

const provider = {
  id: "p1",
  name: "Example Cloud",
  type: "openai",
  capabilities: ["chat"],
  used_by: ["text"],
};

type Capability = { state: string; recaps: boolean; text_provider: "none" | "set" | "unknown" };

/**
 * What the server answers: the Watch Companion capability, the AI providers
 * and the admin settings. Saving a text provider turns `recaps` on and sets
 * `text_provider`, as the server does. `providers` replaces the provider list.
 */
function serve(initial: Capability, providers?: () => Promise<unknown>) {
  let capability = initial;
  mocks.v2.mockImplementation(
    async (
      operation: string,
      options?: { body?: { values?: Record<string, string> }; onResponse?: (r: Response) => void },
    ) => {
      switch (operation) {
        case "GET /api/v2/capabilities/watch-companion":
          return { allowed: true, just_said: true, revision: "r1", ...capability };
        case "GET /api/v2/admin/ai/providers":
          return providers ? providers() : { providers: [provider], types: [] };
        case "GET /api/v2/admin/settings/effective":
          options?.onResponse?.(new Response(null, { headers: { ETag: '"settings-v1"' } }));
          return { "ai.text_provider_id": "" };
        case "PUT /api/v2/admin/settings":
          if (options?.body?.values?.["ai.text_provider_id"]) {
            capability = { ...capability, recaps: true, text_provider: "set" };
          }
          return { values: {}, restart_required: false };
        default:
          throw new Error(`unexpected request ${operation}`);
      }
    },
  );
}

const movies = {
  id: 1,
  name: "Movies",
  type: "movies",
  paths: ["/media"],
  intro_detection_enabled: false,
  dialogue_processing_enabled: true,
} as Library;

function Editor({ library }: { library: Library }) {
  const form = useLibraryForm({ library });
  return (
    <>
      <AdvancedFields form={form} chapterThumbnailsSupported />
      <button onClick={() => form.submit()}>Save</button>
    </>
  );
}

/** The AI Services save of a text provider, beside a button that opens the library editor. */
function ProviderSaveHarness() {
  const update = useUpdateServerSettings();
  const [editing, setEditing] = useState(false);
  const save = () => update.mutate({ "ai.text_provider_id": "p1" });
  return (
    <>
      <button onClick={save}>Save provider</button>
      <button onClick={() => setEditing(true)}>Open editor</button>
      {update.isSuccess && <p>Provider saved</p>}
      {editing && <Editor library={movies} />}
    </>
  );
}

function newClient() {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } });
}

function renderEditor(library: Library = movies) {
  const client = newClient();
  render(
    <QueryClientProvider client={client}>
      <Editor library={library} />
    </QueryClientProvider>,
  );
  return client;
}

beforeEach(() => {
  mocks.mutate.mockReset().mockResolvedValue(movies);
  mocks.v2.mockReset();
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
});

describe("Process dialogue card in the library editor", () => {
  // The consent switch must always be reachable for turning off: with no AI
  // provider set, a library that is on can still be switched off and saved.
  it("lets an admin turn the switch off when no AI provider is set", async () => {
    serve({ state: "available", recaps: false, text_provider: "none" });
    const user = userEvent.setup();
    renderEditor();

    const dialogue = await screen.findByRole("switch", { name: "Process dialogue" });
    expect(dialogue).toBeEnabled();
    await user.click(dialogue);
    await user.click(screen.getByRole("button", { name: "Save" }));

    expect(mocks.mutate.mock.calls[0]![0]).toMatchObject({
      id: 1,
      body: { dialogue_processing_enabled: false },
    });
  });

  // The card is what an admin consents to, so in every provider state it must
  // carry the text that says what recaps and Ask send.
  it.each([
    {
      provider: "no provider",
      capability: { state: "available", recaps: false, text_provider: "none" },
      providers: undefined,
      expected: englishText(
        "web.admin.common.libraryEditor.advanced.dialogueAskWithProviderUnnamedDescription",
      ),
    },
    {
      provider: "a named provider",
      capability: { state: "available", recaps: true, text_provider: "set" },
      providers: undefined,
      expected: englishText(
        "web.admin.common.libraryEditor.advanced.dialogueAskWithProviderDescription",
        {
          provider: "Example Cloud",
        },
      ),
    },
    {
      provider: "a provider without a name",
      capability: { state: "available", recaps: true, text_provider: "set" },
      providers: () => new Promise(() => {}),
      expected: englishText(
        "web.admin.common.libraryEditor.advanced.dialogueAskWithProviderUnnamedDescription",
      ),
    },
  ] as const)(
    "says what recaps and Ask send with $provider",
    async ({ capability, providers, expected }) => {
      serve(capability, providers);
      renderEditor();

      await screen.findByRole("switch", { name: "Process dialogue" });
      await waitFor(() =>
        expect(screen.queryByText(expected), "the card's description with Ask").not.toBeNull(),
      );
      // The text before Ask.
      expect(screen.queryByText(/on this server\. Just said/)).not.toBeInTheDocument();
    },
  );

  // Saving a text provider turns recaps and Ask on, so the consent text the admin
  // reads next must name that provider, not the no-provider text a cached
  // capability from before the save still holds.
  it("names the new provider after a text provider is saved", async () => {
    serve({ state: "available", recaps: false, text_provider: "none" });
    const user = userEvent.setup();
    const client = newClient();
    client.setQueryData(WATCH_COMPANION_CAPABILITY_KEY, {
      state: "available",
      allowed: true,
      just_said: true,
      revision: "r0",
      recaps: false,
      text_provider: "none",
    });
    render(
      <QueryClientProvider client={client}>
        <ProviderSaveHarness />
      </QueryClientProvider>,
    );
    await waitFor(() =>
      expect(mocks.v2).toHaveBeenCalledWith(
        "GET /api/v2/admin/settings/effective",
        expect.anything(),
      ),
    );
    await waitFor(() => expect(client.isFetching()).toBe(0));

    await user.click(screen.getByRole("button", { name: "Save provider" }));
    await screen.findByText("Provider saved");
    await user.click(screen.getByRole("button", { name: "Open editor" }));

    expect(await screen.findByText(/now Example Cloud/)).toBeInTheDocument();
    expect(screen.queryByText(/No text provider is set/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Set up a text provider/)).not.toBeInTheDocument();
  });

  // A selected ChatGPT account that is paused or signed out, and a failed
  // provider read, leave `recaps` off while recaps and Ask send as soon as the
  // provider works. The card must not say that nothing is sent, nor lock the
  // switch.
  it.each(["set", "unknown"] as const)(
    "keeps the switch usable when recaps are off and the provider state is %s",
    async (textProvider) => {
      serve({ state: "available", recaps: false, text_provider: textProvider });
      renderEditor({ ...movies, dialogue_processing_enabled: false });

      expect(await screen.findByRole("switch", { name: "Process dialogue" })).toBeEnabled();
      expect(screen.getByText(/set in AI Services/)).toBeInTheDocument();
      expect(screen.queryByText(/No text provider is set/)).not.toBeInTheDocument();
      expect(screen.queryByText(/Set up a text provider/)).not.toBeInTheDocument();
    },
  );

  // Nothing reads the switch while the server has dialogue off, so the card is
  // not shown, and a save that never showed it must not change the saved value.
  it("hides the card and keeps the saved setting when the server has dialogue off", async () => {
    serve({ state: "disabled", recaps: false, text_provider: "none" });
    const user = userEvent.setup();
    const client = renderEditor();

    const credits = await screen.findByRole("switch", { name: /credits markers/i });
    await waitFor(() =>
      expect(mocks.v2).toHaveBeenCalledWith(
        "GET /api/v2/capabilities/watch-companion",
        expect.anything(),
      ),
    );
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(screen.queryByRole("switch", { name: "Process dialogue" })).not.toBeInTheDocument();

    await user.click(credits);
    await user.click(screen.getByRole("button", { name: "Save" }));

    const saved = mocks.mutate.mock.calls[0]![0];
    expect(saved.body).toMatchObject({ intro_detection_enabled: true });
    expect(saved.body).not.toHaveProperty("dialogue_processing_enabled");
  });
});
