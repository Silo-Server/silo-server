import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { useEffect } from "react";
import { MemoryRouter, useLocation, useNavigate } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { stubRadixDom } from "@/pages/adminPage.test-support";
import { tvKeys } from "@/hooks/queries/tv";
import { API_READ_TIMEOUT_MS } from "@/api/requestDeadline";
import { V2TimeoutError } from "@/api/v2/request";
import { v2Problem } from "@/api/v2/problems.test-support";
import type { TVGuidePageQuery, TVOnNowItem } from "@/api/v2/tv";
import {
  card,
  channel,
  cleanupLiveTVHarness,
  inUse,
  MINUTE,
  pickInControl,
  renderLiveTV,
  resetLiveTVHarness,
  server,
  slot,
} from "./LiveTV.test-support";
import LiveTV from "./LiveTV";

vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
const v2 = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2,
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({ profileId: server.profileId }),
  isCapturedProfileAuthorityActive: (context: { profileId: string }) =>
    context.profileId === server.profileId,
}));
vi.mock("@/components/tv/LazyPersonalChannelDialog", () => ({
  LazyPersonalChannelDialog: ({ onSaved }: { onSaved: (id: string) => void }) => (
    <button onClick={() => onSaved("pc_one")}>Save draft</button>
  ),
}));
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

const renderPage = (entry?: string) => renderLiveTV(<LiveTV />, entry);

/** Where the page's router is, and a way to move it, for a test that goes back and forward. */
const router: { navigate?: ReturnType<typeof useNavigate>; pathname?: string; search?: string } =
  {};
function Probe() {
  const navigate = useNavigate();
  const { pathname, search } = useLocation();
  useEffect(() => {
    Object.assign(router, { navigate, pathname, search });
  });
  return null;
}
/** The page in its providers, as one tree that can be drawn again (another profile, the same tab). */
function mount(entry = "/live") {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const tree = () => (
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[entry]}>
        <Probe />
        <LiveTV />
      </MemoryRouter>
    </QueryClientProvider>
  );
  const view = render(tree());
  return {
    ...view,
    tree,
    go: async (to: string) => act(async () => void (await router.navigate!(to))),
    search: () => router.search ?? "",
  };
}
const layoutButton = (name: string) =>
  within(screen.getByRole("group", { name: "Layout" })).getByRole("button", { name });
const viewButton = (name: string) =>
  within(screen.getByRole("group", { name: "View" })).getByRole("button", { name });
const chip = (name: RegExp) => screen.getByRole("button", { name });
const lastCollection = () =>
  (server.onNowQueries.at(-1) as { collection_id?: string; favorites?: boolean } | undefined) ?? {};

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

describe("managing a profile's channels", () => {
  beforeEach(() => {
    v2.mockReset();
  });

  it("can restore an empty guide without creation rights, even after a stale write", async () => {
    server.visibility = true;
    server.onNow = [[]];
    server.collections = [];
    v2.mockRejectedValueOnce(v2Problem(412, "precondition_failed", "Changed."));
    renderPage();
    fireEvent.click(await screen.findByRole("button", { name: "Manage channels" }));
    const dialog = within(await screen.findByRole("dialog"));
    expect(dialog.queryByRole("tab", { name: "My channels" })).toBeNull();
    const toggle = await dialog.findByRole("switch", { name: "Show server channels" });
    fireEvent.click(toggle);
    await waitFor(() => expect(server.toastError).toHaveBeenCalledOnce());
    expect(v2).toHaveBeenCalledExactlyOnceWith(
      "PUT /api/v2/tv/server-channels",
      expect.objectContaining({
        timeoutMs: API_READ_TIMEOUT_MS,
        body: { show: true },
        headers: { "If-Match": '"hidden"' },
      }),
    );
    expect(server.listQueries).toContainEqual(expect.objectContaining({ manage: true }));
    expect(toggle).not.toBeChecked();
  });

  it("binds hide and Undo to the channel's individual state and original profile", async () => {
    stubRadixDom();
    server.personal = true;
    const view = mount();
    v2.mockImplementation(
      async (op: string, options: { onResponse?: (response: Response) => void }) => {
        if (op.startsWith("PUT "))
          options.onResponse?.(new Response(null, { status: 204, headers: { ETag: '"mark-42"' } }));
      },
    );
    const hide = async () => {
      const menu = within(await card("The Glass Horizon")).getByRole("button", {
        name: /More for 1 Cinema One/,
      });
      fireEvent.pointerDown(menu, { button: 0, ctrlKey: false });
      fireEvent.click(await screen.findByRole("menuitem", { name: "Hide channel" }));
      await waitFor(() => expect(server.toastSuccess).toHaveBeenCalledOnce());
      return server.toastSuccess.mock.calls[0]![1].action?.onClick;
    };
    const undo = await hide();
    expect(v2).toHaveBeenCalledWith(
      "PUT /api/v2/tv/hidden-channels/{channel_id}",
      expect.objectContaining({ path: { channel_id: "ch-1" }, headers: { "If-Match": '"shown"' } }),
    );
    undo();
    await waitFor(() =>
      expect(v2).toHaveBeenCalledWith(
        "DELETE /api/v2/tv/hidden-channels/{channel_id}",
        expect.objectContaining({
          path: { channel_id: "ch-1" },
          headers: { "If-Match": '"mark-42"' },
        }),
      ),
    );
    server.toastSuccess.mockClear();
    v2.mockResolvedValueOnce(undefined);
    expect(await hide()).toBeUndefined();
    server.toastSuccess.mockClear();
    const stale = await hide();
    server.profileId = "profile-2";
    view.rerender(view.tree());
    await card("The Glass Horizon");
    await act(async () => stale());
    expect(v2).toHaveBeenCalledTimes(4);
  });

  it.each(["on-now", "grid"])(
    "waits for a saved channel, then clears filters and focuses it without tuning (%s)",
    async (view) => {
      server.personal = true;
      server.lastChannel = "ch-1";
      server.guide = ({ start, end }: TVGuidePageQuery) => ({
        start,
        end,
        server_time: new Date().toISOString(),
        lineup_revision: server.lineupRevision,
        items: (server.onNow[0] as TVOnNowItem[]).map(({ channel }) => ({
          channel,
          cells: [
            {
              start_at: start,
              end_at: end,
              status: "program",
              program: slot(channel.name, Date.parse(start), Date.parse(end)).program,
            },
          ],
        })),
      });
      const saved = { id: "pc_one", name: "Morning", build_state: "pending" };
      v2.mockImplementation(async () => ({ items: [{ ...saved }] }));
      renderPage(`/live?view=${view}&show=favorites&q=quiet&type=movie`);
      fireEvent.click(await screen.findByRole("button", { name: "New channel" }));
      fireEvent.click(screen.getByRole("button", { name: "Save draft" }));
      await screen.findByText("Morning");
      saved.build_state = "ready";
      server.onNow[0]!.unshift({
        channel: channel(saved.id, saved.name, "", { personal: true }),
        reason: "no_program",
      });
      server.lineupRevision = "ready";
      await act(async () => {
        await server.queryClient!.invalidateQueries({
          queryKey: tvKeys.personal(server.profileId),
        });
      });
      const watch = await screen.findByRole(view === "grid" ? "button" : "link", {
        name: "Watch Morning",
      });
      await waitFor(() => expect(watch).toHaveFocus());
      if (view === "grid") {
        const panel = within(screen.getByRole("complementary"));
        expect(panel.getByRole("link", { name: "Watch Morning" })).toHaveAttribute(
          "href",
          "/live/watch/pc_one",
        );
        fireEvent.click(screen.getByRole("gridcell", { name: /^Cinema One/ }));
        expect(panel.getByRole("link", { name: "Watch 1 Cinema One" })).toHaveAttribute(
          "href",
          "/live/watch/ch-1",
        );
      }
      expect(screen.getByRole("searchbox")).toHaveValue("");
      expect(server.tuneCalls).toHaveLength(0);
    },
  );

  it.each(["conflict", "lost response"])(
    "reconciles a delete against the confirmed version after %s",
    async (outcome) => {
      server.personal = true;
      const item = { id: "pc_one", name: "My movies", build_state: "ready" };
      let reads = 0;
      v2.mockImplementation(
        async (op: string, options: { onResponse?: (response: Response) => void }) => {
          if (op === "GET /api/v2/tv/personal-channels") {
            if (++reads > 1 && outcome === "lost response") return { items: [] };
            return { items: [{ ...item, name: reads > 1 ? "Other edit" : "My movies" }], page: {} };
          }
          if (op === "GET /api/v2/tv/personal-channels/{id}") {
            options.onResponse?.(new Response(null, { headers: { ETag: '"r2"' } }));
            return item;
          }
          if (op === "DELETE /api/v2/tv/personal-channels/{id}") {
            if (outcome === "lost response") throw new V2TimeoutError(op, API_READ_TIMEOUT_MS);
            throw v2Problem(412, "precondition_failed", "Changed.");
          }
          throw new Error(op);
        },
      );
      renderPage();
      fireEvent.click(await screen.findByRole("button", { name: "Manage channels" }));
      fireEvent.click(await screen.findByRole("button", { name: /Delete.*My movies/ }));
      const confirm = within(await screen.findByRole("alertdialog"));
      fireEvent.click(confirm.getByRole("button", { name: "Delete" }));
      if (outcome === "conflict") await screen.findByText("Other edit");
      else {
        await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
        expect(screen.queryByText("My movies")).toBeNull();
      }
      expect(v2).toHaveBeenCalledWith(
        "DELETE /api/v2/tv/personal-channels/{id}",
        expect.objectContaining({
          timeoutMs: API_READ_TIMEOUT_MS,
          path: { id: "pc_one" },
          headers: { "If-Match": '"r2"' },
        }),
      );
      expect(v2.mock.calls.some(([op]) => op.includes("/admin/"))).toBe(false);
    },
  );
});

describe("coming back to Live", () => {
  it("uses the personal lineup for both views and drops it when another profile takes over", async () => {
    server.personal = true;
    const view = mount("/live?show=mine");
    const own = expect.objectContaining({ include_personal: true, personal_only: true });
    await waitFor(() => expect(server.onNowQueries).toContainEqual(own));
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(server.guideQueries).toContainEqual(own));
    server.personal = false;
    server.profileId = "profile-2";
    server.onNowQueries = [];
    view.rerender(view.tree());
    await waitFor(() => expect(server.onNowQueries).not.toHaveLength(0));
    expect(server.onNowQueries[0]).not.toHaveProperty("include_personal");
    expect(server.onNowQueries[0]).not.toHaveProperty("personal_only");
    expect(view.search()).toBe("");
  });

  it("keeps standalone browsing in history but Back after Stop cannot retune a docked station", async () => {
    const view = mount("/live?view=on-now");
    await card("The Glass Horizon");
    fireEvent.click(screen.getByRole("link", { name: "Watch 2 Prestige Drama" }));
    await waitFor(() => expect(router.pathname).toBe("/live/watch/ch-2"));
    // As the player docks, then stops, it replaces its own entry each time.
    await act(async () => router.navigate!("/live/watch/ch-2?dock=1", { replace: true }));
    fireEvent.click(
      within(await card("The Glass Horizon")).getByRole("link", { name: "Watch 1 Cinema One" }),
    );
    await waitFor(() => expect(router.pathname).toBe("/live/watch/ch-1"));
    await act(async () => router.navigate!("/live", { replace: true }));
    await act(async () => router.navigate!(-1));
    expect(router.pathname).toBe("/live");
    expect(view.search()).toBe("?view=on-now");
  });

  it("opens in the view, and on the collection, the profile left it in", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pickInControl(/^Movies/);
    await waitFor(() => expect(inUse()).toBe("Movies"));
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    first.unmount();

    renderPage();
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true");
    await waitFor(() => expect(inUse()).toBe("Movies"));
  });

  it("is each profile's own", async () => {
    const first = mount();
    await card("The Glass Horizon");
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    // Another profile, in the same tab, with the page still open.
    server.profileId = "profile-2";
    first.rerender(first.tree());
    await waitFor(() => expect(viewButton("On Now")).toHaveAttribute("aria-pressed", "true"));
    fireEvent.click(layoutButton("List"));
    // And back: the first profile's own view, and none of the second's layout.
    server.profileId = "profile-1";
    first.rerender(first.tree());
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    fireEvent.click(viewButton("On Now"));
    await card("The Glass Horizon");
    expect(layoutButton("Cards")).toHaveAttribute("aria-pressed", "true");
  });

  it("asks only for the collection it was left on: never every channel first", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pickInControl(/^Movies/);
    await waitFor(() => expect(lastCollection().collection_id).toBe("col-1"));
    first.unmount();
    server.onNowQueries = [];
    renderPage();
    await waitFor(() => expect(server.onNowQueries.length).toBeGreaterThan(0));
    await waitFor(() => expect(inUse()).toBe("Movies"));
    expect(
      (server.onNowQueries as { collection_id?: string }[]).map((query) => query.collection_id),
    ).toEqual(Array(server.onNowQueries.length).fill("col-1"));
    // The first paint already had the collection: "All" was never the pressed one.
    expect(chip(/^All/)).toHaveAttribute("aria-pressed", "false");
  });

  it("follows the address when it changes its mind about the view, and drops it once the viewer chooses", async () => {
    const view = mount("/live?view=grid");
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    // Back or forward to an address that asks for the other view.
    await view.go("/live?view=on-now");
    await waitFor(() => expect(viewButton("On Now")).toHaveAttribute("aria-pressed", "true"));
    // The viewer's own choice clears what the address asked for, so a reload keeps it.
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    expect(view.search()).not.toContain("view=");
  });

  it("still comes back to a collection whose hiding failed", async () => {
    server.setHidden.mockRejectedValueOnce(new Error("down"));
    const first = renderPage();
    await card("The Glass Horizon");
    await pickInControl(/^Movies/);
    await waitFor(() => expect(inUse()).toBe("Movies"));
    fireEvent.click(await screen.findByRole("button", { name: "Hide collection" }));
    await waitFor(() => expect(server.toastError).toHaveBeenCalled());
    await waitFor(() => expect(inUse()).toBe("Movies"));
    first.unmount();
    renderPage();
    await waitFor(() => expect(inUse()).toBe("Movies"));
  });

  it("gives way to what the address asks for: a view, a collection, or favorites", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pickInControl(/^Movies/);
    await waitFor(() => expect(inUse()).toBe("Movies"));
    fireEvent.click(viewButton("Full Guide"));
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    first.unmount();

    // A link to On Now with favorites: neither the kept view nor the kept collection is put back.
    const linked = renderPage("/live?view=on-now&show=favorites");
    await waitFor(() => expect(chip(/^Favorites/)).toHaveAttribute("aria-pressed", "true"));
    expect(viewButton("On Now")).toHaveAttribute("aria-pressed", "true");
    await waitFor(() => expect(inUse()).toBeNull());
    linked.unmount();

    // A link said nothing lasting: the next plain visit is as the viewer left it.
    renderPage("/live?view=grid");
    await waitFor(() => expect(viewButton("Full Guide")).toHaveAttribute("aria-pressed", "true"));
    await waitFor(() => expect(inUse()).toBe("Movies"));
  });

  it("forgets a collection once the viewer goes back to every channel, and one that is gone", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    await pickInControl(/^Movies/);
    await waitFor(() => expect(lastCollection().collection_id).toBe("col-1"));
    fireEvent.click(chip(/^All/));
    await waitFor(() => expect(chip(/^All/)).toHaveAttribute("aria-pressed", "true"));
    first.unmount();
    const second = renderPage();
    await card("The Glass Horizon");
    expect(chip(/^All/)).toHaveAttribute("aria-pressed", "true");
    await pickInControl(/^Movies/);
    await waitFor(() => expect(inUse()).toBe("Movies"));
    second.unmount();

    // The collection is no longer offered to the profile.
    server.collections = [];
    renderPage();
    await card("The Glass Horizon");
    await waitFor(() => expect(chip(/^All/)).toHaveAttribute("aria-pressed", "true"));
    expect(inUse()).toBeNull();
  });
});

describe("the On Now list's numbers", () => {
  it("draws each channel's number once, in a column wide enough to leave the name its room", async () => {
    renderPage();
    await card("The Glass Horizon");
    fireEvent.click(layoutButton("List"));
    const row = await card("The Glass Horizon");
    const numbers = within(row).getAllByTestId("channel-number");
    expect(numbers).toHaveLength(1);
    expect(numbers[0]).toHaveTextContent(/^1$/);
    expect(numbers[0]!.closest("div")).toHaveClass("sm:w-60", "lg:w-64");
  });

  it("keeps the numbers' column from the start when a channel further down the lineup has one", async () => {
    const now = Date.now();
    // Forty channels with nothing on and no number, then one with a number: past the first screenful.
    server.onNow = [
      [
        ...Array.from({ length: 40 }, (_, index) => ({
          channel: { ...channel(`plain-${index}`, `Plain ${index}`, ""), number: undefined },
          now: slot(`Show ${index}`, now - MINUTE, now + 30 * MINUTE),
        })),
        {
          channel: channel("numbered", "Numbered", "101"),
          now: slot("Late Show", now - MINUTE, now + 30 * MINUTE),
        },
      ],
    ];
    renderPage();
    await screen.findByRole("group", { name: "Layout" });
    fireEvent.click(layoutButton("List"));
    const list = (await screen.findByRole("article", { name: "Show 0" })).closest("ul")!;
    expect(screen.queryByRole("article", { name: "Late Show" })).toBeNull();
    expect(list).toHaveAttribute("data-numbered");
  });
});

describe("another profile in the same tab", () => {
  it("finds none of the search and filters of the one before, now or on the way back", async () => {
    const page = mount("/live");
    fireEvent.change(await screen.findByRole("searchbox"), { target: { value: "private words" } });
    await waitFor(() => expect(page.search()).toContain("q=private+words"));
    await page.go("/live?group=News");
    await waitFor(() => expect(screen.getByRole("searchbox")).toHaveValue(""));

    server.profileId = "profile-2";
    page.rerender(page.tree());
    await act(async () => void (await router.navigate!(-1)));
    await waitFor(() => expect(page.search()).not.toContain("private"));
    expect(screen.getByRole("searchbox")).toHaveValue("");
    expect(JSON.stringify([server.guideQueries, server.onNowQueries].flat().slice(-2))).not.toMatch(
      /private/,
    );
  });

  it("finds none of its filters in the guide opened from a later program either", async () => {
    for (const item of server.onNow[0] as TVOnNowItem[]) item.channel.group = "News";
    const start = Date.now() + 3 * 60 * MINUTE;
    server.found.set("ch-1", {
      by: "upcoming",
      program_id: "p-later",
      program_title: "Velvet Meridian",
      program_start_at: new Date(start).toISOString(),
      program_end_at: new Date(start + 60 * MINUTE).toISOString(),
    });
    const page = mount("/live?group=News");
    fireEvent.change(await screen.findByRole("searchbox"), { target: { value: "velvet" } });
    fireEvent.click(await screen.findByTestId("upcoming-match"));
    await waitFor(() => expect(page.search()).toContain("channel=ch-1"));
    expect(page.search()).toContain("group=News");
    server.profileId = "profile-2";
    page.rerender(page.tree());
    await waitFor(() => expect(page.search()).not.toContain("News"));
  });

  it("starts clean when it takes over the page as it is", async () => {
    const page = mount("/live");
    fireEvent.change(await screen.findByRole("searchbox"), { target: { value: "private words" } });
    await waitFor(() => expect(page.search()).toContain("q=private+words"));
    server.profileId = "profile-2";
    page.rerender(page.tree());
    expect(await screen.findByRole("searchbox")).toHaveValue("");
    expect(page.search()).not.toContain("private");
  });
});
