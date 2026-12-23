import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { expect, it, vi } from "vitest";

import type { AIProvider } from "@/hooks/queries/admin/aiProviders";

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

/** The settings page holds which row is open. */
function ProvidersList() {
  const [expanded, setExpanded] = useState<string | null>(null);
  return (
    <AIProvidersList
      providers={[provider]}
      types={types}
      expanded={expanded}
      onExpandedChange={setExpanded}
    />
  );
}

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
      <ProvidersList />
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
