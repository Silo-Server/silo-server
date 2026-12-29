import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";

import type { AIProvider } from "@/hooks/queries/admin/aiProviders";

import AISettings from "./AISettings";
import { AIProvidersList } from "./AIProviders";

const mocks = vi.hoisted(() => ({ v2: vi.fn() }));
vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const provider: AIProvider = {
  id: "openai-1",
  type: "openai",
  name: "OpenAI",
  base_url: "https://api.openai.com",
  has_api_key: true,
  capabilities: ["chat"],
  used_by: ["text"],
};
const types = [
  {
    type: "openai" as const,
    label: "OpenAI",
    default_base_url: "https://api.openai.com",
    capabilities: ["chat" as const],
    key_required: true,
  },
];

// Omitting the key keeps the stored one; an empty string erases it. An edit
// that never touched the key must not send one.
it.each([
  ["an edit that leaves the key alone", false, undefined],
  ["a chosen clear", true, ""],
])("sends the key only for %s", async (_name, clear, wantKey) => {
  mocks.v2.mockReset().mockResolvedValue(provider);
  const user = userEvent.setup();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <AIProvidersList providers={[provider]} types={types} />
    </QueryClientProvider>,
  );
  await user.click(screen.getByRole("button", { name: "Manage" }));
  const panel = screen.getByRole("group", { name: "OpenAI" });
  await user.type(within(panel).getByLabelText("Name"), " work");
  if (clear) await user.click(within(panel).getByRole("button", { name: "Clear saved value" }));
  await user.click(within(panel).getByRole("button", { name: "Save" }));

  const update = () =>
    mocks.v2.mock.calls.find(
      ([operation]) => operation === "PATCH /api/v2/admin/ai/providers/{id}",
    );
  await waitFor(() => expect(update()).toBeDefined());
  expect(update()![1].body).toMatchObject({ name: "OpenAI work" });
  expect(update()![1].body.api_key).toBe(wantKey);
});

it("warns about an unlisted text model but still lets the admin test a manual name", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { enabled: false } } });
  client.setQueryData(["admin", "serverSettings", null], {
    "ai.text_provider_id": provider.id,
    "ai.chat_model": "custom",
  });
  client.setQueryData(["admin", "serverSettings", "sensitive-status"], { configured: [] });
  client.setQueryData(["admin", "ai", "providers"], { providers: [provider], types });
  const modelsKey = ["admin", "ai", "providers", provider.id, "models"];
  client.setQueryData(modelsKey, { success: true, models: [] });
  const user = userEvent.setup();
  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <AISettings />
      </QueryClientProvider>
    </MemoryRouter>,
  );

  const tile = within(screen.getByRole("group", { name: "Text model" }));
  expect(await tile.findByText("Configured")).toBeVisible();
  client.setQueryData(modelsKey, { success: true, models: [{ id: "listed" }] });
  expect(await tile.findByText("Model not listed")).toBeVisible();
  // Ollama adds the default tag to the names it lists.
  client.setQueryData(modelsKey, { success: true, models: [{ id: "custom:latest" }] });
  expect(await tile.findByText("Configured")).toBeVisible();
  client.setQueryData(modelsKey, { success: true, models: [{ id: "listed" }] });
  expect(await tile.findByText("Model not listed")).toBeVisible();
  await user.click(tile.getByRole("button", { name: "Manage" }));
  const model = tile.getByRole("textbox", { name: "Model" });
  expect(model).toHaveValue("custom");
  expect(tile.getByRole("button", { name: "Test text model" })).toBeEnabled();
  expect(tile.getByText(/doesn’t list this model/)).toBeVisible();
  await user.clear(model);
  await user.type(model, "listed");
  expect(tile.queryByText(/doesn’t list this model/)).toBeNull();
});

// These names all work, so a warning about them would be false.
it.each([
  ["openrouter", "openai/gpt-6:nitro", "openai/gpt-6"],
  ["openrouter", "openai/gpt-6-20261221", "openai/gpt-6"],
  ["ollama", "Llama3", "llama3:latest"],
  ["gemini", "models/gemini-3-pro", "gemini-3-pro"],
  // A gateway can route names it doesn't list, such as Azure deployments.
  ["custom", "my-deployment", "gpt-6"],
] as const)("accepts a model %s doesn’t list under that name: %s", async (type, saved, listed) => {
  const client = new QueryClient({ defaultOptions: { queries: { enabled: false } } });
  client.setQueryData(["admin", "serverSettings", null], {
    "ai.text_provider_id": provider.id,
    "ai.chat_model": saved,
  });
  client.setQueryData(["admin", "serverSettings", "sensitive-status"], { configured: [] });
  client.setQueryData(["admin", "ai", "providers"], { providers: [{ ...provider, type }], types });
  client.setQueryData(["admin", "ai", "providers", provider.id, "models"], {
    success: true,
    models: [{ id: listed }],
  });
  render(
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <AISettings />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  const tile = within(screen.getByRole("group", { name: "Text model" }));
  expect(await tile.findByText("Configured")).toBeVisible();
});
