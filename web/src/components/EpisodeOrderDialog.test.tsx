/**
 * The episode order dialog keeps a conflicting save open for another try and
 * names the order saved meanwhile.
 */
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import EpisodeOrderDialog from "@/components/EpisodeOrderDialog";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), {
    success: vi.fn(),
    error: vi.fn(),
    loading: vi.fn(),
    dismiss: vi.fn(),
  }),
}));

installV2Recorder();
vi.stubGlobal(
  "ResizeObserver",
  class {
    observe() {}
    unobserve() {}
    disconnect() {}
  },
);

const ID = "series-1";
const GET_ORDER = "GET /api/v2/admin/items/{id}/episode-order";
const GET_SEASONS = "GET /api/v2/admin/items/{id}/custom-seasons";
const PUT_ORDER = "PUT /api/v2/admin/items/{id}/episode-order";

function orderState(
  layout: "seasons" | "absolute" | "custom",
  choice: { order_id?: string; file_order?: string; order_name?: string } = {},
) {
  return {
    inherited: false,
    library_provider: "tvdb",
    order_name: choice.order_name ?? "",
    choice: {
      provider: "tvdb",
      order_id: choice.order_id ?? "",
      file_order: choice.file_order ?? "",
      layout,
    },
    providers: [
      {
        provider: "tvdb",
        supported: true,
        failed: false,
        orders: [
          {
            id: "official",
            name: "Aired Order",
            kind: "aired",
            season_count: 2,
            episode_count: 3,
            is_default: true,
          },
          {
            id: "dvd",
            name: "DVD Order",
            kind: "dvd",
            season_count: 1,
            episode_count: 3,
            is_default: false,
          },
        ],
      },
    ],
  };
}

const episode = (n: number, season: number) => ({
  key: `tvdb:${n}`,
  title: `Episode title ${n}`,
  provider_season: season,
  provider_episode: n,
  file: `Show - S0${season}E0${n}.mkv`,
  placed_automatically: false,
});

function seasonsAnswer(call: RecordedCall) {
  const query = call.query ?? {};
  return {
    saved: !query.start_over,
    structure_provider: "tvdb",
    choice: {
      provider: (query.provider as string) ?? "tvdb",
      order_id: (query.order_id as string) ?? "",
      file_order: (query.file_order as string) ?? "",
      layout: "custom",
    },
    seasons: [
      {
        number: 1,
        title: "",
        overview: "",
        provider_title: "First arc",
        provider_overview: "",
        episodes: [episode(1, 1), episode(2, 1)],
      },
      {
        number: 2,
        title: "",
        overview: "",
        provider_title: "Second arc",
        provider_overview: "",
        episodes: [episode(3, 2)],
      },
      { number: 0, title: "", overview: "", provider_title: "Specials", episodes: [] },
    ],
    file_count: 3,
    matched_files: 3,
    unmatched_files: [] as string[],
    file_order_fits: [{ file_order: "", matched_files: 3, titled_files: 0, title_matches: 0 }],
  };
}

function show() {
  v2Recorder.answer(GET_ORDER, orderState("seasons"));
  v2Recorder.answer(GET_SEASONS, (call: RecordedCall) => seasonsAnswer(call));
  const onOpenChange = vi.fn();
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([
    {
      path: "/",
      element: (
        <EpisodeOrderDialog contentId={ID} title="The Show" open onOpenChange={onOpenChange} />
      ),
    },
  ]);
  render(
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return { onOpenChange };
}

async function pickDVDOrder() {
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: /^Episode order.*TVDB aired order/ }));
  await user.click(await screen.findByRole("radio", { name: /DVD Order/ }));
  return user;
}

describe("EpisodeOrderDialog", () => {
  it("keeps the dialog and the choice when someone else saved first", async () => {
    const { onOpenChange } = show();
    await screen.findByRole("heading", { name: /First arc/ });
    const current = '"order#9"';
    v2Recorder.answer(PUT_ORDER, () => {
      throw new V2ProblemError(
        "setAdminEpisodeOrder",
        {
          type: "precondition_failed",
          title: "Precondition failed",
          status: 412,
          detail: "stale",
          instance: "urn:silo:request:test",
        },
        null,
        current,
      );
    });
    const user = await pickDVDOrder();
    // What the other admin saved, which the dialog reads after the refusal.
    v2Recorder.answer(
      GET_ORDER,
      orderState("absolute", { order_id: "dvd", order_name: "DVD Order" }),
    );
    await user.click(screen.getByRole("button", { name: "Apply order" }));

    expect(
      await screen.findByText(
        /Someone else changed this series' episode order since you opened it\. It's now TVDB “DVD Order” · one season\./,
      ),
    ).toBeInTheDocument();
    expect(onOpenChange).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: /^Episode order.*DVD Order/ })).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Apply order" }));
    await waitFor(() => expect(v2Recorder.callsOf(PUT_ORDER)).toHaveLength(2));
    expect(v2Recorder.callsOf(PUT_ORDER)[1]?.headers["If-Match"]).toBe(current);
    expect(v2Recorder.callsOf(PUT_ORDER)[1]?.body).toMatchObject({ order_id: "dvd" });
  });
});
