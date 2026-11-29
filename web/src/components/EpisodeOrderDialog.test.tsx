/**
 * The episode order dialog: one read per order picked, unsaved choices
 * guarded, a conflicting save kept open for another try and naming the order
 * saved meanwhile, Escape during a keyboard drag left to the drag, and how the
 * files fit: titles that disagree lead, the offered reading named like the
 * order, and specials counted apart from episodes.
 */
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import EpisodeOrderDialog from "@/components/EpisodeOrderDialog";
import { useHasUnsavedChanges } from "@/hooks/useUnsavedChanges";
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

interface Fits {
  matched_files?: number;
  unmatched_files?: string[];
  file_order_fits?: {
    file_order: string;
    matched_files: number;
    titled_files: number;
    title_matches: number;
  }[];
  specials?: (Omit<ReturnType<typeof episode>, "file"> & { file?: string })[];
}

function seasonsAnswer(call: RecordedCall, fits: Fits = {}) {
  const query = call.query ?? {};
  const { specials = [], ...fileFits } = fits;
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
      { number: 0, title: "", overview: "", provider_title: "Specials", episodes: specials },
    ],
    file_count: 3,
    matched_files: 3,
    unmatched_files: [] as string[],
    file_order_fits: [{ file_order: "", matched_files: 3, titled_files: 0, title_matches: 0 }],
    ...fileFits,
  };
}

function UnsavedProbe() {
  return <output aria-label="unsaved">{String(useHasUnsavedChanges())}</output>;
}

function show(
  layout: "seasons" | "custom" = "seasons",
  { state = orderState(layout), fits }: { state?: ReturnType<typeof orderState>; fits?: Fits } = {},
) {
  v2Recorder.answer(GET_ORDER, state);
  v2Recorder.answer(GET_SEASONS, (call: RecordedCall) => seasonsAnswer(call, fits));
  const onOpenChange = vi.fn();
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const router = createMemoryRouter([
    {
      path: "/",
      element: (
        <>
          <UnsavedProbe />
          <EpisodeOrderDialog contentId={ID} title="The Show" open onOpenChange={onOpenChange} />
        </>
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
  it("reads each order picked once", async () => {
    show();
    await screen.findByRole("heading", { name: /First arc/ });
    expect(v2Recorder.callsOf(GET_SEASONS)).toHaveLength(1);

    await pickDVDOrder();
    await waitFor(() => expect(v2Recorder.callsOf(GET_SEASONS)).toHaveLength(2));
    expect(v2Recorder.callsOf(GET_SEASONS)[1]?.query).toMatchObject({
      start_over: true,
      order_id: "dvd",
    });
  });

  it("reports an order picked but not applied as unsaved", async () => {
    show();
    await screen.findByRole("heading", { name: /First arc/ });
    expect(screen.getByLabelText("unsaved")).toHaveTextContent("false");

    await pickDVDOrder();
    await waitFor(() => expect(screen.getByLabelText("unsaved")).toHaveTextContent("true"));
  });

  it("asks before closing with an order picked but not applied", async () => {
    const { onOpenChange } = show();
    await screen.findByRole("heading", { name: /First arc/ });
    const user = await pickDVDOrder();

    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(await screen.findByText("Discard your changes?")).toBeInTheDocument();
    expect(screen.getByText("The series keeps its current episode order.")).toBeInTheDocument();
    expect(onOpenChange).not.toHaveBeenCalled();
  });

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

  it("leaves Escape during a keyboard drag to the drag", async () => {
    const { onOpenChange } = show("custom");
    const dialog = await screen.findByRole("dialog");
    const handle = await within(dialog).findByRole("button", { name: "Drag Season 1 · First arc" });

    handle.focus();
    fireEvent.keyDown(handle, { key: " ", code: "Space" });
    // The keyboard sensor listens for the next keys from a later task.
    await act(() => new Promise((resolve) => setTimeout(resolve, 0)));
    fireEvent.keyDown(handle, { key: "ArrowDown", code: "ArrowDown" });
    fireEvent.keyDown(handle, { key: "Escape", code: "Escape" });
    await act(() => new Promise((resolve) => setTimeout(resolve, 0)));

    expect(onOpenChange).not.toHaveBeenCalled();
    expect(screen.queryByText("Discard your changes?")).not.toBeInTheDocument();
  });

  it("names the offered file reading like the order it reads", async () => {
    show("seasons", {
      state: orderState("seasons", {
        order_id: "dvd",
        file_order: "tvdb",
        order_name: "DVD Order",
      }),
      fits: {
        matched_files: 2,
        unmatched_files: ["Show - S03E09.mkv"],
        file_order_fits: [
          { file_order: "tvdb", matched_files: 2, titled_files: 0, title_matches: 0 },
          { file_order: "order", matched_files: 3, titled_files: 0, title_matches: 0 },
        ],
      },
    });

    expect(
      await screen.findByRole("button", { name: "Read files as TVDB “DVD Order”" }),
    ).toBeInTheDocument();
  });

  it("leads with files that would play under another episode's title", async () => {
    show("seasons", {
      fits: {
        file_order_fits: [{ file_order: "", matched_files: 3, titled_files: 3, title_matches: 1 }],
      },
    });

    expect(
      await screen.findByText("2 files would play under a different episode's title"),
    ).toBeInTheDocument();
    // Every file is placed, but not every title agrees: the badge is no
    // all-clear.
    expect(screen.getByText("Every file placed")).toHaveClass("text-warning-label");
  });

  it("counts specials apart from episodes", async () => {
    show("seasons", {
      fits: {
        specials: [
          { ...episode(4, 0), file: undefined },
          { ...episode(5, 0), file: undefined },
        ],
      },
    });

    const episodes = await screen.findByText("3 of 3 episodes have a file");
    expect(screen.getByText("0 of 2 specials have a file")).toBeInTheDocument();
    // Specials without files are usual: nothing to warn about.
    expect(episodes).not.toHaveClass("text-warning-label");
  });
});
