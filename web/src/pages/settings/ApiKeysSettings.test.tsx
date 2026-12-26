import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import ApiKeysSettings from "./ApiKeysSettings";

const mocks = vi.hoisted(() => ({
  capability: vi.fn(),
  profile: vi.fn(),
  create: vi.fn(),
}));

vi.mock("@/hooks/queries/personalApiKeys", () => ({
  usePersonalApiKeyScopes: () => ({
    data: mocks.capability(),
    isLoading: false,
    isError: mocks.capability() === undefined,
  }),
  usePersonalApiKeys: () => ({
    data: { pages: [{ items: [] }] },
    isLoading: false,
    isError: false,
    hasNextPage: false,
  }),
  useCreatePersonalApiKey: () => ({ mutateAsync: mocks.create, isPending: false }),
  useRevokePersonalApiKey: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({
    data: [
      { id: "parent", name: "Will", is_primary: true },
      { id: "kid", name: "Kid", is_primary: false },
    ],
  }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: mocks.profile() }),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1, role: "user" } }) }));

// Radix measures its checkbox and select.
class MockResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
vi.stubGlobal("ResizeObserver", MockResizeObserver);

const scopes = [
  { name: "watch:read", description: "Read watch history.", audience: "user" },
  { name: "admin:users", description: "Manage users.", audience: "admin" },
  { name: "tv:channels:read", audience: "user", profile_only: true },
  {
    name: "tv:channels:write",
    audience: "user",
    profile_only: true,
    requires_scope: "tv:channels:read",
  },
];

describe("Settings › API Keys", () => {
  beforeEach(() => {
    mocks.capability.mockReturnValue({
      available: true,
      user_keys_enabled: true,
      max_user_keys: 25,
      scopes,
    });
    mocks.create.mockResolvedValue({ key: "sa_shown_once" });
  });
  afterEach(() => {
    cleanup();
    vi.clearAllMocks();
  });

  it("drops profile-only scopes when switching to an account key and requires read for writes", async () => {
    mocks.profile.mockReturnValue({ id: "parent", name: "Will", is_primary: true });
    render(<ApiKeysSettings />);
    fireEvent.click(screen.getByRole("button", { name: "Create Key" }));
    fireEvent.change(screen.getByLabelText("Label"), { target: { value: "Sync" } });
    fireEvent.click(screen.getByLabelText("watch:read"));
    expect(screen.queryByLabelText("tv:channels:read")).toBeNull();

    // Typing W cycles between Whole account and Will in the closed picker.
    fireEvent.keyDown(screen.getByRole("combobox"), { key: "w" });
    const read = await screen.findByLabelText("tv:channels:read");
    const write = screen.getByLabelText("tv:channels:write") as HTMLButtonElement;
    expect(write.disabled).toBe(true);
    fireEvent.click(read);
    fireEvent.click(write);
    expect(write.getAttribute("aria-checked")).toBe("true");
    fireEvent.click(read);
    expect(write.getAttribute("aria-checked")).toBe("false");
    fireEvent.click(read);
    fireEvent.keyDown(screen.getByRole("combobox"), { key: "w" });
    await waitFor(() => expect(screen.queryByLabelText("tv:channels:read")).toBeNull());
    fireEvent.click(screen.getByRole("button", { name: "Create" }));
    expect(mocks.create).toHaveBeenCalledWith({
      label: "Sync",
      scopes: ["watch:read"],
      profileId: undefined,
    });
  });

  it("gives a profile other than the primary one a key for itself only, with user scopes", async () => {
    mocks.profile.mockReturnValue({ id: "kid", name: "Kid", is_primary: false });
    render(<ApiKeysSettings />);
    fireEvent.click(screen.getByRole("button", { name: "Create Key" }));
    expect(screen.queryByLabelText("Acts as")).toBeNull();
    expect(screen.queryByLabelText("admin:users")).toBeNull();
    fireEvent.change(screen.getByLabelText("Label"), { target: { value: "Sync" } });
    fireEvent.click(screen.getByLabelText("watch:read"));
    fireEvent.click(screen.getByRole("button", { name: "Create" }));
    await waitFor(() =>
      expect(mocks.create).toHaveBeenCalledWith({
        label: "Sync",
        scopes: ["watch:read"],
        profileId: "kid",
      }),
    );
    expect(await screen.findByText("sa_shown_once")).toBeTruthy();
    // A profile key is told it needs no profile header.
    expect(screen.getByText(/always acts as Kid/)).toBeTruthy();
    expect(screen.queryByText(/X-Profile-Id/)).toBeNull();
  });
});
