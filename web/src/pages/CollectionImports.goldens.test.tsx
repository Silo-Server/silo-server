/**
 * Goldens: what a save sends for a saved synced list. An admin save sends the
 * whole source_config; a personal save sends only what changed.
 */
import { fireEvent, screen, within } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Library } from "@/api/types";
import {
  adminCollection,
  adminCollectionList,
  adminSyncedCollection,
  personalSyncedCollection,
} from "@/test/fixtures/collectionAnswers";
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
});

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
});
