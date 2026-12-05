import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { stubRadixDom } from "@/pages/adminPage.test-support";

import AISettings from "./AISettings";

stubRadixDom();

const { settings, capabilitiesFailed, settingsLoad, providersLoad } = vi.hoisted(() => ({
  settings: { current: {} as Record<string, string> },
  capabilitiesFailed: { current: false },
  settingsLoad: {
    state: "loaded" as "loaded" | "failed" | "notStarted",
    refetch: (() => {}) as () => void,
  },
  providersLoad: {
    state: "loaded" as "loaded" | "failed" | "paused",
    refetch: (() => {}) as () => void,
  },
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => {
    if (settingsLoad.state === "failed")
      return { data: undefined, isLoading: false, isError: true, refetch: settingsLoad.refetch };
    // A query that has not started (no profile yet) or is paused offline.
    if (settingsLoad.state === "notStarted")
      return { data: undefined, isLoading: false, isError: false, refetch: settingsLoad.refetch };
    return { data: settings.current, isLoading: false };
  },
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] }, isError: false }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useCheckAdminSettingsConnection: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/aiProviders", () => ({
  useAIProviders: () => {
    if (providersLoad.state === "failed")
      return { data: undefined, isLoading: false, isError: true, refetch: providersLoad.refetch };
    // A retry with no list yet, paused offline: pending but not loading.
    if (providersLoad.state === "paused")
      return { data: undefined, isPending: true, isLoading: false, isError: false };
    return {
      data: {
        providers: [
          { id: "oa", name: "OpenAI", type: "openai", capabilities: ["chat"] },
          { id: "other", name: "Other", type: "anthropic", capabilities: ["chat"] },
        ],
        types: [],
      },
      isPending: false,
      isLoading: false,
    };
  },
  useRefreshAIProviders: () => vi.fn(),
  useAIProviderModels: () => ({ data: { models: [] } }),
  useAIProviderCreatePending: () => false,
}));
vi.mock("@/hooks/queries/admin/chatgpt", () => ({
  useAdminAICapabilities: () =>
    capabilitiesFailed.current
      ? { data: undefined, isSuccess: false, isFetching: false }
      : {
          data: {
            chatgpt_sign_in: true,
            reasoning_levels: [],
            openai_service_tiers: ["default", "priority"],
          },
          isSuccess: true,
          isFetching: false,
        },
  useChatGPTStatus: () => ({ data: undefined }),
  useChatGPTModels: () => ({ data: undefined }),
}));
vi.mock("@/hooks/useRestartKeys", () => ({ useRestartKeys: () => ({ has: () => false }) }));
vi.mock("./AIProviders", () => ({ AIProvidersList: () => null }));
vi.mock("./ChatGPTConnection", () => ({ ChatGPTConnection: () => null }));

const page = (
  <MemoryRouter>
    <AISettings />
  </MemoryRouter>
);

async function pick(label: string, option: string) {
  await userEvent.click(screen.getByRole("combobox", { name: label }));
  await userEvent.click(screen.getByRole("option", { name: option }));
}

async function openTextTile() {
  await userEvent.click(screen.getAllByRole("button", { name: "Manage" })[0]!);
}

describe("AI text model edits stay where the admin can see them", () => {
  beforeEach(() => {
    localStorage.clear();
    capabilitiesFailed.current = false;
    settings.current = {
      "ai.auth_mode": "api_key",
      "ai.text_provider_id": "oa",
      "ai.chat_model": "gpt-test",
    };
  });

  it("keeps a chosen service tier in view after switching to a provider without tiers", async () => {
    render(page);
    await openTextTile();
    // The text tile's own Advanced section comes first.
    const advanced = screen.getAllByRole("button", { name: /Advanced/ })[0]!;
    if (advanced.getAttribute("aria-expanded") !== "true") await userEvent.click(advanced);
    await pick("Service tier", "Fast/Priority");
    await pick("Provider", "Other");

    expect(screen.getByRole("combobox", { name: "Service tier" })).toHaveTextContent(
      "Fast/Priority",
    );
  });

  it("lets a kept service tier go back to Default while capabilities are unavailable", async () => {
    const { rerender } = render(page);
    await openTextTile();
    const advanced = screen.getAllByRole("button", { name: /Advanced/ })[0]!;
    if (advanced.getAttribute("aria-expanded") !== "true") await userEvent.click(advanced);
    await pick("Service tier", "Fast/Priority");
    capabilitiesFailed.current = true;
    // A new element, so the page renders again with the failed request.
    rerender(
      <MemoryRouter>
        <AISettings />
      </MemoryRouter>,
    );
    await pick("Service tier", "Default");

    expect(screen.queryByRole("combobox", { name: "Service tier" })).not.toBeInTheDocument();
    expect(screen.queryByText(/unsaved change/)).not.toBeInTheDocument();
  });

  it("lets a kept service tier go back to the saved tier while capabilities are unavailable", async () => {
    settings.current["ai.service_tier"] = "ultrafast";
    const { rerender } = render(page);
    await openTextTile();
    const advanced = screen.getAllByRole("button", { name: /Advanced/ })[0]!;
    if (advanced.getAttribute("aria-expanded") !== "true") await userEvent.click(advanced);
    await pick("Service tier", "Fast/Priority");
    capabilitiesFailed.current = true;
    rerender(
      <MemoryRouter>
        <AISettings />
      </MemoryRouter>,
    );
    await pick("Service tier", "Ultrafast");

    expect(screen.queryByText(/unsaved change/)).not.toBeInTheDocument();
  });

  it("takes back a staged provider when the ChatGPT plan is chosen", async () => {
    render(page);
    await openTextTile();
    await pick("Provider", "Other");
    await pick("Provider", "ChatGPT plan");

    // Only the switch to the plan is staged.
    expect(screen.getByText("1 unsaved change")).toBeInTheDocument();
  });
});

describe("AI settings that have not loaded", () => {
  beforeEach(() => {
    settingsLoad.refetch = vi.fn();
    providersLoad.refetch = vi.fn();
    settings.current = { "ai.auth_mode": "api_key", "ai.text_provider_id": "oa" };
  });
  afterEach(() => {
    settingsLoad.state = "loaded";
    providersLoad.state = "loaded";
  });

  it("shows a load error with Retry and no form", async () => {
    settingsLoad.state = "failed";
    render(page);

    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
    expect(screen.queryByRole("switch")).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(settingsLoad.refetch).toHaveBeenCalledOnce();
  });

  it("shows a load error with Retry, not a removed provider, when the provider list fails", async () => {
    providersLoad.state = "failed";
    render(page);

    expect(screen.getByRole("alert")).toBeInTheDocument();
    expect(screen.queryByRole("switch")).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox")).not.toBeInTheDocument();
    expect(screen.queryByText("Removed provider")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    expect(providersLoad.refetch).toHaveBeenCalledOnce();
    expect(settingsLoad.refetch).not.toHaveBeenCalled();
  });

  it.each([
    ["the settings request starts", () => (settingsLoad.state = "notStarted")],
    ["a provider list retry runs offline", () => (providersLoad.state = "paused")],
  ])("holds the skeleton, not the form, before %s", (_, arrange) => {
    arrange();
    render(page);

    expect(screen.getByRole("status")).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    expect(screen.queryByRole("textbox")).not.toBeInTheDocument();
  });
});
