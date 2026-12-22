import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { ProfileHomeSections } from "./ProfileHomeSections";

const mocks = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: mocks.request,
}));
vi.mock("@/lib/recipes", async () => ({
  ...(await vi.importActual<typeof import("@/lib/recipes")>("@/lib/recipes")),
  fetchRecipeCatalog: () => Promise.resolve({ categories: {} }),
}));

beforeEach(() => {
  setAccessToken("token");
  setProfileId("admin");
});

function show(updatesOff: boolean | undefined) {
  mocks.request.mockImplementation((operation: string) =>
    Promise.resolve(
      operation.endsWith("/sections/settings")
        ? {
            items: [
              {
                id: "s-1",
                section_type: "recently_added",
                title: "Recently Added",
                default_title: "Recently Added",
                featured: false,
                item_limit: 20,
                hidden: false,
                is_custom: false,
                customized: false,
                position: 0,
                visible_to_profile: true,
              },
            ],
            updates_off: updatesOff,
          }
        : { items: [] },
    ),
  );
  render(
    <QueryClientProvider client={new QueryClient()}>
      <ProfileHomeSections userId={7} profileId="p-1" profileName="Robin" />
    </QueryClientProvider>,
  );
}

async function resetText() {
  await userEvent.click(screen.getByRole("button", { name: "Reset to default" }));
  return within(await screen.findByRole("alertdialog")).getByText(/Robin's Home goes back/);
}

it("says when the profile turned off updates, and that a reset keeps its Home from then", async () => {
  show(true);
  await screen.findByText("Recently Added");
  expect(screen.getByRole("note")).toHaveTextContent(
    "Robin turned off updates from the server. Home keeps the server's rows from then",
  );
  expect(await resetText()).toHaveTextContent("rows from when Robin turned updates off");
});

// A server on an earlier version sends no updates_off.
it.each([false, undefined])("shows no note while updates are on (%s)", async (updatesOff) => {
  show(updatesOff);
  await screen.findByText("Recently Added");
  expect(screen.queryByRole("note")).toBeNull();
  expect(await resetText()).toHaveTextContent("section order and visibility");
});
