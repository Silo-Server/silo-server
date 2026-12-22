/**
 * Goldens: the requests the synced-list paths send, admin and personal: the
 * editor's Synced list step (a pasted MDBList link and its List order, a TMDB
 * chart, a TMDB list link, a template pick with its poster and an MDBList
 * search pick), the Synced list editor for a saved list (including an MDBList
 * list's order), both scopes. New synced lists are
 * imported unpinned, and a save never sends `featured`.
 */
import { act, fireEvent, screen, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Library } from "@/api/types";
import {
  adminCapabilities,
  adminCollection,
  adminCollectionList,
  adminSyncedCollection,
  personalCapabilities,
  personalSyncedCollection,
} from "@/test/fixtures/collectionAnswers";
import { artworkTile, chooseArtwork } from "@/test/collectionArtwork";
import { goldens } from "@/test/fixtures/collectionBodies";
import { installV2Recorder, v2Recorder } from "@/test/v2Recorder";
import { prepareEditorPage, saveBar, showEditorPage } from "./collectionEditorPage.test-support";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({ data: [{ id: "p-owner", name: "Owner" }] }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p-owner" } }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: libraries }),
}));
vi.mock("@/hooks/queries/libraries", async () => ({
  ...(await vi.importActual<typeof import("@/hooks/queries/libraries")>(
    "@/hooks/queries/libraries",
  )),
  useUserLibraries: () => ({ data: libraries }),
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), warning: vi.fn(), error: vi.fn() } }));

const libraries = [{ id: 1, name: "Movies", type: "movies" }] as Library[];

installV2Recorder();

beforeEach(() => {
  prepareEditorPage();
  v2Recorder.answer("GET /api/v2/admin/collections", adminCollectionList(adminCollection));
  v2Recorder.answer("GET /api/v2/admin/collections/templates", templateCatalog);
  v2Recorder.answer("GET /api/v2/collections/templates", templateCatalog);
  v2Recorder.answer("GET /api/v2/admin/collections/template-bundles", { bundles: [] });
});

const templateCatalog = {
  categories: [
    {
      category: "trending",
      label: "Trending",
      templates: [
        {
          id: "tmdb_trending_movies_week",
          title: "Trending Movies This Week",
          description: "Top trending movies on TMDB.",
          icon: "🎬",
          category: "trending",
          source: "tmdb",
          media_kind: "movie",
          default_limit: 50,
          default_sync_schedule: "0 4 * * *",
          poster_path: "https://images.example/templates/trending-movies.jpg",
          tmdb: { preset: "trending", media_type: "movie", time_window: "week" },
        },
      ],
    },
    {
      category: "custom",
      label: "Custom",
      templates: [
        {
          id: "mdblist_custom",
          title: "Custom MDBList",
          description: "Any public MDBList list.",
          icon: "📋",
          category: "custom",
          source: "mdblist",
          media_kind: "mixed",
          mdblist: { url: "" },
        },
      ],
    },
  ],
};

async function type(label: string, value: string) {
  fireEvent.change(await screen.findByLabelText(label), { target: { value } });
}

/** Save from the editor page, which then returns to the list. */
async function saveAndWait(count: number) {
  fireEvent.click(within(saveBar()).getByRole("button", { name: "Save" }));
  await vi.waitFor(() => expect(v2Recorder.writes()).toHaveLength(count));
  await vi.waitFor(() =>
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull(),
  );
}

/** A saved server list, as the editor reads it and as the list shows it. */
function answerAdmin(collection: object) {
  v2Recorder.answer("GET /api/v2/admin/collections/{id}", collection);
  v2Recorder.answer("GET /api/v2/admin/collections", adminCollectionList(collection));
}

/** Create collection, then wait until the editor has left for the list. */
async function createAndLeave() {
  fireEvent.click(screen.getByRole("button", { name: "Create collection" }));
  await screen.findByText(/^(Admin collections|Collections) page$/);
}

describe("admin Synced list step", () => {
  it("imports a pasted MDBList link, unpinned", async () => {
    showEditorPage("/admin/collections/new?type=synced&source=mdblist&libraryId=1");
    await type("Name", "Top Watched");
    await type("Or paste any MDBList link", "https://mdblist.com/lists/user/top-watched/json");
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual(goldens.adminImportMDBList);
  });

  it("imports a pasted MDBList link in the list's custom order", async () => {
    showEditorPage("/admin/collections/new?type=synced&source=mdblist&libraryId=1");
    await type("Name", "Top Watched");
    await type("Or paste any MDBList link", "https://mdblist.com/lists/user/top-watched");
    const order = screen.getByRole("radiogroup", { name: "MDBList order" });
    expect(within(order).getByRole("radio", { name: "MDBList ranking" })).toBeChecked();
    fireEvent.click(within(order).getByRole("radio", { name: "Custom order" }));
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        operation: "POST /api/v2/admin/collections/import/mdblist",
        body: expect.objectContaining({
          url: "https://mdblist.com/lists/user/top-watched?sort=usort",
        }),
      }),
    ]);
  });

  it("starts another list on MDBList ranking, not the last list's order", async () => {
    showEditorPage("/admin/collections/new?type=synced&source=mdblist&libraryId=1");
    await type("Name", "Top Watched");
    await type("Or paste any MDBList link", "https://mdblist.com/lists/user/sitcoms?sort=usort");
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
    await type("Or paste any MDBList link", "https://mdblist.com/lists/user/top-watched");
    expect(screen.getByRole("radio", { name: "MDBList ranking" })).toBeChecked();
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        body: expect.objectContaining({ url: "https://mdblist.com/lists/user/top-watched" }),
      }),
    ]);
  });

  it("imports a TMDB chart", async () => {
    showEditorPage("/admin/collections/new?type=synced&source=tmdb_chart&libraryId=1");
    fireEvent.click(await screen.findByRole("radio", { name: /^Trending/ }));
    expect(screen.getByLabelText("Name")).toHaveValue("Trending Today");
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual(goldens.adminImportTMDBChart);
  });

  it("imports a TMDB list", async () => {
    showEditorPage("/admin/collections/new?type=synced&source=tmdb_list&libraryId=1");
    await type("Name", "Festival Picks");
    await type("Paste a TMDB list link", "https://www.themoviedb.org/list/310-festival-picks");
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual(goldens.adminImportTMDBList);
  });

  it("creates from a TMDB template pick with its server poster", async () => {
    showEditorPage("/admin/collections/new?type=synced&libraryId=1");
    fireEvent.click(await screen.findByRole("radio", { name: "Trending Movies This Week" }));
    expect(
      within(await artworkTile("poster")).getByRole("img", { name: "Poster preview" }),
    ).toHaveAttribute("src", "https://images.example/templates/trending-movies.jpg");
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual(goldens.adminTemplateTMDB);
  });

  it("creates from a list picked in MDBList search", async () => {
    v2Recorder.answer("GET /api/v2/collections/import/mdblist/search", {
      configured: true,
      items: [mdblistSearchHit],
    });
    showEditorPage("/admin/collections/new?type=synced&libraryId=1");
    await type("Search lists", "oscar");
    fireEvent.click(await screen.findByRole("radio", { name: "Oscar Winners" }));
    await createAndLeave();
    expect(v2Recorder.callsOf("GET /api/v2/collections/import/mdblist/search")).toEqual([
      expect.objectContaining({ query: { q: "oscar" } }),
    ]);
    expect(v2Recorder.writes()).toEqual(goldens.adminTemplateMDBListPick);
  });

  it("creates from one of the server MDBList account's own lists, private ones included", async () => {
    v2Recorder.answer("GET /api/v2/admin/collections/capabilities", {
      ...adminCapabilities,
      mdblist_account_lists: true,
    });
    v2Recorder.answer("GET /api/v2/admin/collections/mdblist/lists", {
      configured: true,
      items: [ownMDBList("Weekend Picks", "weekend-picks", true)],
    });
    showEditorPage("/admin/collections/new?type=synced&libraryId=1");
    const pick = await screen.findByRole("radio", { name: "Weekend Picks" });
    expect(pick).toHaveAccessibleDescription(/^Private/);
    fireEvent.click(pick);
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        operation: "POST /api/v2/admin/collections/import/mdblist",
        body: expect.objectContaining({
          title: "Weekend Picks",
          url: "https://mdblist.com/lists/alice/weekend-picks/json",
          library_ids: ["1"],
        }),
      }),
    ]);
  });
});

describe("personal Synced list step", () => {
  it("creates from a TMDB template pick with its server poster", async () => {
    showEditorPage("/collections/new?type=synced");
    fireEvent.click(await screen.findByRole("radio", { name: "Trending Movies This Week" }));
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual(goldens.personalTemplateTMDB);
  });

  it("creates from one of the profile's own MDBList lists, searched with MDBList search off", async () => {
    v2Recorder.answer("GET /api/v2/collections/capabilities", {
      ...personalCapabilities,
      mdblist_search: false,
      mdblist_account_lists: true,
    });
    v2Recorder.answer("GET /api/v2/collections/import/mdblist/mine", {
      configured: true,
      items: [
        ownMDBList("Weekend Picks", "weekend-picks", true),
        ownMDBList("Holiday Movies", "holiday-movies", false),
      ],
    });
    showEditorPage("/collections/new?type=synced");
    // MDBList search being off disables browsing, not the profile's own lists.
    expect(await screen.findByLabelText("Search lists")).toBeEnabled();
    await type("Search lists", "weekend");
    const pick = await screen.findByRole("radio", { name: "Weekend Picks" });
    expect(pick).toHaveAccessibleDescription(/^Private/);
    expect(screen.queryByRole("radio", { name: "Holiday Movies" })).toBeNull();
    fireEvent.click(pick);
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        operation: "POST /api/v2/collections/import/mdblist",
        body: expect.objectContaining({
          title: "Weekend Picks",
          url: "https://mdblist.com/lists/alice/weekend-picks/json",
        }),
      }),
    ]);
  });

  it("keeps Custom order when the pasted list is then picked from the profile's lists", async () => {
    v2Recorder.answer("GET /api/v2/collections/capabilities", {
      ...personalCapabilities,
      mdblist_account_lists: true,
    });
    v2Recorder.answer("GET /api/v2/collections/import/mdblist/mine", {
      configured: true,
      items: [ownMDBList("Weekend Picks", "weekend-picks", true)],
    });
    showEditorPage("/collections/new?type=synced");
    await type("Or paste any MDBList link", "https://mdblist.com/lists/alice/weekend-picks");
    fireEvent.click(screen.getByRole("radio", { name: "Custom order" }));
    await type("Search lists", "weekend");
    fireEvent.click(await screen.findByRole("radio", { name: "Weekend Picks" }));
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
  });

  it("takes Custom order from a pasted link that asks for it", async () => {
    showEditorPage("/collections/new?type=synced");
    await type("Name", "Sitcoms");
    await type("Or paste any MDBList link", "https://mdblist.com/lists/user/sitcoms?sort=usort");
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        operation: "POST /api/v2/collections/import/mdblist",
        body: expect.objectContaining({ url: "https://mdblist.com/lists/user/sitcoms?sort=usort" }),
      }),
    ]);
  });

  it("keeps MDBList ranking picked over a pasted Custom Order link while the link is tidied", async () => {
    showEditorPage("/collections/new?type=synced");
    await type("Name", "Sitcoms");
    await type(
      "Or paste any MDBList link",
      "https://mdblist.com/lists/user/sitcoms?sort=usort#top",
    );
    fireEvent.click(screen.getByRole("radio", { name: "MDBList ranking" }));
    await type("Or paste any MDBList link", "https://mdblist.com/lists/user/sitcoms?sort=usort");
    expect(screen.getByRole("radio", { name: "MDBList ranking" })).toBeChecked();
    await createAndLeave();
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        operation: "POST /api/v2/collections/import/mdblist",
        body: expect.objectContaining({ url: "https://mdblist.com/lists/user/sitcoms" }),
      }),
    ]);
  });

  it("tells a profile without an MDBList connection where to connect it", async () => {
    v2Recorder.answer("GET /api/v2/collections/capabilities", {
      ...personalCapabilities,
      mdblist_account_lists_connectable: true,
    });
    showEditorPage("/collections/new?type=synced");
    expect(await screen.findByRole("link", { name: "Settings › Watch providers" })).toHaveAttribute(
      "href",
      "/settings/watch-providers",
    );
  });
});

const mdblistSearchHit = {
  id: "4242",
  user_id: "7",
  user_name: "cinephile",
  name: "Oscar Winners",
  slug: "oscar-winners",
  description: "Best Picture winners.",
  media_type: "movie",
  items: 96,
  likes: 12,
  url: "https://mdblist.com/lists/cinephile/oscar-winners",
};

describe("admin Synced list editor", () => {
  it("sends the whole MDBList source_config with a changed limit", async () => {
    answerAdmin(
      adminSyncedCollection("mdblist", {
        source_url: "https://mdblist.com/lists/user/top-watched/json",
        source_config: {
          mode: "mdblist_json",
          url: "https://mdblist.com/lists/user/top-watched/json",
          limit: 50,
        },
      }),
    );
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    const limit = await screen.findByRole("spinbutton", { name: "Max titles" });
    fireEvent.change(limit, { target: { value: "100" } });
    fireEvent.blur(limit);
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual(goldens.adminEditMDBList);
  });

  /** A saved server MDBList list following `link`. */
  function answerSavedMDBList(link: string) {
    answerAdmin(
      adminSyncedCollection("mdblist", {
        source_url: link,
        source_config: { mode: "mdblist_json", url: link },
      }),
    );
  }

  /** The one save sent `link` as the list's source. */
  function expectMDBListSent(link: string) {
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        body: expect.objectContaining({
          source_url: link,
          source_config: { mode: "mdblist_json", url: link },
        }),
      }),
    ]);
  }

  it("opens a list saved in its custom order on Custom order, and keeps it through a rename", async () => {
    const link = "https://mdblist.com/lists/user/sitcoms/json?sort=usort";
    answerSavedMDBList(link);
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    expect(await screen.findByRole("radio", { name: "Custom order" })).toBeChecked();
    // The source card shows the list, not the order's query.
    expect(screen.getByText("mdblist.com/lists/user/sitcoms")).toBeInTheDocument();
    await type("Name", "Sitcoms");
    await saveAndWait(1);
    expectMDBListSent(link);
  });

  it("keeps both saved links through a rename when they name different lists", async () => {
    // Sync falls back to source_url when source_config's link fails, so a rename keeps both.
    answerAdmin(
      adminSyncedCollection("mdblist", {
        source_url: "https://mdblist.com/lists/user/picks/json",
        source_config: {
          mode: "mdblist_json",
          url: "https://mdblist.com/lists/user/old-picks/json",
        },
      }),
    );
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    await type("Name", "Sitcoms");
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        body: expect.objectContaining({
          source_url: "https://mdblist.com/lists/user/picks/json",
          source_config: {
            mode: "mdblist_json",
            url: "https://mdblist.com/lists/user/old-picks/json",
          },
        }),
      }),
    ]);
  });

  it("keeps the order when an http link is replaced with the https one", async () => {
    answerSavedMDBList("https://mdblist.com/lists/user/top-watched/json");
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.click(await screen.findByRole("button", { name: "Change link" }));
    await type("MDBList link", "http://www.mdblist.com/lists/user/sitcoms");
    fireEvent.click(screen.getByRole("radio", { name: "Custom order" }));
    await type("MDBList link", "https://mdblist.com/lists/user/sitcoms");
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
  });

  it("takes Custom order from a changed link that asks for it", async () => {
    answerSavedMDBList("https://mdblist.com/lists/user/top-watched/json");
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.click(await screen.findByRole("button", { name: "Change link" }));
    await type("MDBList link", "https://mdblist.com/lists/user/sitcoms?sort=usort");
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
    await saveAndWait(1);
    expectMDBListSent("https://mdblist.com/lists/user/sitcoms?sort=usort");
  });

  it("sends a stored link the save didn't change as it is", async () => {
    const link = "https://mdblist.com/lists/user/sitcoms/json?sort=usort&sortorder=desc";
    answerSavedMDBList(link);
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    expect(await screen.findByRole("radio", { name: "Custom order" })).toBeChecked();
    await type("Name", "Sitcoms");
    await saveAndWait(1);
    expectMDBListSent(link);
  });

  it("changes only the order of a stored link when the order changes", async () => {
    answerSavedMDBList("https://mdblist.com/lists/user/sitcoms/json?sortorder=desc");
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.click(await screen.findByRole("radio", { name: "Custom order" }));
    await saveAndWait(1);
    expectMDBListSent("https://mdblist.com/lists/user/sitcoms/json?sortorder=desc&sort=usort");
  });

  it("keeps Custom order through edits that end on the same list", async () => {
    const link = "https://mdblist.com/lists/user/sitcoms/json?sort=usort";
    answerSavedMDBList(link);
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.click(await screen.findByRole("button", { name: "Change link" }));
    // A stray character names another list for a moment; removing it brings the order back.
    await type("MDBList link", "https://mdblist.com/lists/user/sitcomsx");
    await type("MDBList link", "https://mdblist.com/lists/user/sitcoms");
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
    // A new list keeps the order picked for it while only its link's form changes.
    await type("MDBList link", "https://mdblist.com/lists/user/top-watched");
    fireEvent.click(screen.getByRole("radio", { name: "Custom order" }));
    // Typed a key at a time, "/j" to "/jso" are still the same list.
    for (const ending of ["/j", "/js", "/jso", "/json"]) {
      await type("MDBList link", `https://mdblist.com/lists/user/top-watched${ending}`);
    }
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
    await saveAndWait(1);
    expectMDBListSent("https://mdblist.com/lists/user/top-watched/json?sort=usort");
  });

  it("keeps MDBList ranking picked over a pasted Custom Order link while the link is tidied", async () => {
    answerSavedMDBList("https://mdblist.com/lists/user/sitcoms/json");
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.click(await screen.findByRole("button", { name: "Change link" }));
    await type("MDBList link", "https://mdblist.com/lists/user/top-watched?sort=usort#top");
    expect(screen.getByRole("radio", { name: "Custom order" })).toBeChecked();
    fireEvent.click(screen.getByRole("radio", { name: "MDBList ranking" }));
    await type("MDBList link", "https://mdblist.com/lists/user/top-watched?sort=usort");
    expect(screen.getByRole("radio", { name: "MDBList ranking" })).toBeChecked();
  });

  it("reads the order of a link an older build stored with /json after its query", async () => {
    answerSavedMDBList("https://mdblist.com/lists/user/sitcoms?sort=usort/json");
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    expect(await screen.findByRole("radio", { name: "Custom order" })).toBeChecked();
  });

  it("sends the list link back in MDBList's ranking when Custom order is turned off", async () => {
    answerSavedMDBList("https://mdblist.com/lists/user/sitcoms/json?sort=usort");
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.click(await screen.findByRole("radio", { name: "MDBList ranking" }));
    await saveAndWait(1);
    expectMDBListSent("https://mdblist.com/lists/user/sitcoms/json");
  });

  it("sends the whole TMDB chart source_config on a rename", async () => {
    answerAdmin(
      adminSyncedCollection("tmdb", {
        source_url: "tmdb://trending/movie/week",
        source_config: {
          mode: "tmdb_preset",
          preset: "trending",
          media_type: "movie",
          time_window: "week",
          limit: 40,
        },
      }),
    );
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    await type("Name", "Trending This Week");
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual(goldens.adminEditTMDBChart);
  });

  it("sends the whole TMDB list source_config on a rename", async () => {
    answerAdmin(
      adminSyncedCollection("tmdb", {
        source_url: "https://www.themoviedb.org/list/310",
        source_config: { mode: "tmdb_list", url: "https://www.themoviedb.org/list/310" },
      }),
    );
    showEditorPage("/admin/collections/c1/edit?libraryId=1");
    await type("Name", "Festival Picks");
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual(goldens.adminEditTMDBList);
  });
});

describe("personal Synced list editor", () => {
  beforeEach(() => {
    v2Recorder.answer(
      "GET /api/v2/collections/{id}",
      personalSyncedCollection("mdblist", {
        source_url: "https://mdblist.com/lists/user/top-watched",
        source_config: { limit: 50, library_ids: [1] },
      }),
    );
  });

  it("sends only what changed", async () => {
    showEditorPage("/collections/c1/edit");
    await type("Name", "Top Watched");
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual(goldens.personalSyncedRename);
  });

  describe("poster removal", () => {
    beforeEach(() => {
      // The list carries the poster until the image DELETE lands.
      let posterUrl = "https://images.example/poster.png";
      v2Recorder.answer("GET /api/v2/collections", () => ({
        items: [{ id: "c1", poster_url: posterUrl }],
      }));
      v2Recorder.answer("DELETE /api/v2/collections/{id}/image", () => {
        posterUrl = "";
        return undefined;
      });
    });

    function posterSlot() {
      return screen.getByRole("group", { name: "Poster" });
    }

    async function removePoster() {
      const router = showEditorPage("/collections/c1/edit");
      await chooseArtwork("poster", "Use the collage");
      expect(within(posterSlot()).queryByRole("img")).toBeNull();
      expect(within(saveBar()).getByText(/Poster not saved/)).toBeTruthy();
      return router;
    }

    it("returns to the list after Save, and opens again from the saved collection", async () => {
      const router = await removePoster();
      await saveAndWait(2);
      expect(router.state.location.pathname).toBe("/collections");

      await act(() => router.navigate("/collections/c1/edit"));
      await screen.findByLabelText("Name");
      expect(within(await artworkTile("poster")).queryByRole("img")).toBeNull();

      // The next save sends the ETag the first one left, so it is not a 412.
      const savedETag = v2Recorder.etag("/api/v2/collections/c1");
      await type("Name", "Top Watched");
      await saveAndWait(3);
      expect(v2Recorder.writes()[2]?.headers["If-Match"]).toBe(savedETag);
    });
  });

  it("changes the order of the link sync reads first when the saved links differ", async () => {
    // Older builds could leave the two saved links on different lists; sync reads source_config's first.
    v2Recorder.answer(
      "GET /api/v2/collections/{id}",
      personalSyncedCollection("mdblist", {
        source_url: "https://mdblist.com/lists/user/old-picks/json",
        source_config: {
          url: "https://mdblist.com/lists/user/picks/json",
          limit: 50,
          library_ids: [1],
        },
      }),
    );
    showEditorPage("/collections/c1/edit");
    fireEvent.click(await screen.findByRole("radio", { name: "Custom order" }));
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        body: expect.objectContaining({
          source_url: "https://mdblist.com/lists/user/picks/json?sort=usort",
        }),
      }),
    ]);
  });

  it("sends only the link when Custom order is picked", async () => {
    showEditorPage("/collections/c1/edit");
    const order = await screen.findByRole("radiogroup", { name: "MDBList order" });
    expect(within(order).getByRole("radio", { name: "MDBList ranking" })).toBeChecked();
    fireEvent.click(within(order).getByRole("radio", { name: "Custom order" }));
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual([
      expect.objectContaining({
        body: {
          name: "Rainy days",
          is_shared: false,
          library_ids: ["1"],
          include_in_server_collections: false,
          source_url: "https://mdblist.com/lists/user/top-watched?sort=usort",
        },
      }),
    ]);
  });

  it("clears Max titles with max_items 0", async () => {
    showEditorPage("/collections/c1/edit");
    const limit = await screen.findByRole("spinbutton", { name: "Max titles" });
    fireEvent.change(limit, { target: { value: "" } });
    fireEvent.blur(limit);
    await saveAndWait(1);
    expect(v2Recorder.writes()).toEqual(goldens.personalSyncedClearLimit);
  });
});

/** One of the key account's own MDBList lists, as the account-list operations answer it. */
function ownMDBList(name: string, slug: string, isPrivate: boolean) {
  return {
    name,
    url: `https://mdblist.com/lists/alice/${slug}`,
    media_types: ["movie"],
    items: 3,
    private: isPrivate,
    dynamic: false,
    owned: true,
  };
}
