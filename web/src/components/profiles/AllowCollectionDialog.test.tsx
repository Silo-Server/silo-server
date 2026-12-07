// @vitest-environment jsdom
import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { Profile } from "@/api/types";

import AllowCollectionDialog from "./AllowCollectionDialog";
import { AllowedTitlesSection } from "./AllowedTitlesSection";

const mocks = vi.hoisted(() => ({
  v2: vi.fn(),
  profiles: [] as Profile[],
  activeProfile: null as Profile | null,
}));

vi.mock("@/api/v2/request", () => ({
  v2: (...args: unknown[]) => mocks.v2(...args),
}));

vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({ data: mocks.profiles }),
}));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: mocks.activeProfile }),
}));

function renderWithQuery(ui: ReactNode) {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  return render(<QueryClientProvider client={client}>{ui}</QueryClientProvider>);
}

beforeEach(() => {
  mocks.v2.mockReset();
  mocks.activeProfile = {
    id: "parent",
    name: "Parent",
    is_primary: true,
    max_content_rating: "",
  } as Profile;
  mocks.profiles = [
    mocks.activeProfile,
    {
      id: "kid",
      name: "Kid",
      is_primary: false,
      max_content_rating: "PG",
      max_advisory_age: null,
    } as Profile,
  ];
});

afterEach(() => {
  cleanup();
});

describe("AllowCollectionDialog (server scope)", () => {
  it("toggles live server collection allowances without offering copy", async () => {
    mocks.v2.mockImplementation(async (endpoint: string) => {
      if (endpoint === "GET /api/v2/profiles/{id}/allowed-server-collections") {
        return { items: [] };
      }
      return undefined;
    });

    renderWithQuery(
      <AllowCollectionDialog
        open
        onOpenChange={() => {}}
        collectionId="srv-1"
        collectionName="Studio Ghibli"
        live
        scope="server"
      />,
    );

    expect(
      screen.getByText(/Titles added as the collection updates are allowed too\./),
    ).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Allow current titles" })).toBeNull();

    const checkbox = await screen.findByRole("checkbox", { name: /Kid/ });
    await waitFor(() => expect((checkbox as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(checkbox);

    await waitFor(() =>
      expect(mocks.v2).toHaveBeenCalledWith(
        "PUT /api/v2/profiles/{id}/allowed-server-collections/{collection_id}",
        { path: { id: "kid", collection_id: "srv-1" } },
      ),
    );
  });
});

describe("AllowedTitlesSection (server collections)", () => {
  it("lists live and paused server collections beside personal ones and removes them", async () => {
    mocks.v2.mockImplementation(async (endpoint: string) => {
      switch (endpoint) {
        case "GET /api/v2/capabilities/title-allowances":
          return { state: "available", server_collections: true };
        case "GET /api/v2/profiles/{id}/allowed-titles":
          return { items: [], page: { has_more: false } };
        case "GET /api/v2/profiles/{id}/allowed-collections":
          return {
            items: [
              {
                collection_id: "per-1",
                name: "Family night",
                item_count: 5,
                live: true,
                allowed_at: "2026-12-01T00:00:00Z",
              },
            ],
          };
        case "GET /api/v2/profiles/{id}/allowed-server-collections":
          return {
            items: [
              {
                collection_id: "srv-live",
                name: "Studio Ghibli",
                item_count: 12,
                live: true,
                allowed_at: "2026-12-03T00:00:00Z",
              },
              {
                collection_id: "srv-hidden",
                name: "Hidden Picks",
                item_count: 3,
                live: false,
                allowed_at: "2026-12-02T00:00:00Z",
              },
            ],
          };
        default:
          return undefined;
      }
    });

    renderWithQuery(<AllowedTitlesSection profileId="kid" />);

    expect(await screen.findByText("Studio Ghibli")).toBeTruthy();
    expect(screen.getByText("Server collection · 12 titles")).toBeTruthy();
    expect(screen.getByText("Hidden Picks")).toBeTruthy();
    expect(
      screen.getByText("Server collection · 3 titles · Paused: this server collection is hidden"),
    ).toBeTruthy();
    expect(screen.getByText("Family night")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Stop allowing Studio Ghibli" }));
    await waitFor(() =>
      expect(mocks.v2).toHaveBeenCalledWith(
        "DELETE /api/v2/profiles/{id}/allowed-server-collections/{collection_id}",
        { path: { id: "kid", collection_id: "srv-live" } },
      ),
    );
  });
});
