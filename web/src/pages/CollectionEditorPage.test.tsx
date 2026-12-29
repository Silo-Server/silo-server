/**
 * The collection editor page for Manual collections, both scopes: titles save
 * as they are added, everything else waits for the save bar, and a save keeps
 * a current token by reading the collection again after every title write.
 */
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { adminCollection, adminCollectionList } from "@/test/fixtures/collectionAnswers";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";
import getCollectionOk from "../../../contracts/api/v2/fixtures/get_collection_ok.json";
import {
  nameField,
  prepareEditorPage,
  saveBar,
  showEditorPage,
} from "./collectionEditorPage.test-support";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());
vi.mock("@/hooks/useDebounce", () => ({ useDebounce: (value: string) => value }));
vi.mock("sonner", () => ({ toast: { success: vi.fn(), warning: vi.fn(), error: vi.fn() } }));

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p-owner", name: "Sam" }, isLoading: false }),
}));
vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({ data: [{ id: "p-owner", name: "Sam" }] }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: LIBRARIES }),
}));

const LIBRARIES = [{ id: 1, name: "Movies", type: "movies" }];

interface Title {
  content_id: string;
  title: string;
  year: number;
}
const HEAT = { content_id: "movie:heat-1995", title: "Heat", year: 1995 };
const ALIEN = { content_id: "movie:alien-1979", title: "Alien", year: 1979 };

installV2Recorder();

/** What the personal and admin item routes answer, per collection. */
let members: string[];

function catalogItem(title: Title) {
  return { ...title, type: "movie", genres: [], status: "matched" };
}

function itemsAnswer() {
  return {
    items: members.map((id, position) => ({
      collection_id: "c1",
      media_item_id: id,
      position,
      added_at: "2026-01-02T03:04:05.000Z",
    })),
    page: { has_more: false },
  };
}

function catalogAnswer(call: RecordedCall) {
  const body = call.body as { collection_id?: string };
  const all = [HEAT, ALIEN];
  const titles = body.collection_id
    ? members.map((id) => all.find((title) => title.content_id === id)!)
    : [HEAT, ALIEN];
  return {
    items: titles.map(catalogItem),
    page: { has_more: false },
    total: titles.length,
    total_exact: true,
    effective_sort: { field: "relevance", order: "desc" },
  };
}

beforeEach(() => {
  prepareEditorPage();
  members = [HEAT.content_id];
  v2Recorder.answer("GET /api/v2/admin/collections/{id}", adminCollection);
  v2Recorder.answer("GET /api/v2/admin/collections", adminCollectionList(adminCollection));
  v2Recorder.answer("GET /api/v2/collections", { items: [getCollectionOk] });
  v2Recorder.answer("GET /api/v2/collections/{id}", getCollectionOk);
  v2Recorder.answer("GET /api/v2/collections/{id}/items", itemsAnswer);
  v2Recorder.answer("GET /api/v2/admin/collections/{id}/items", itemsAnswer);
  const order = () => ({ ordered_ids: [...members], has_more: false });
  v2Recorder.answer("GET /api/v2/collections/{id}/items/order", order);
  v2Recorder.answer("GET /api/v2/admin/collections/{id}/items/order", order);
  v2Recorder.answer("POST /api/v2/catalog/query", catalogAnswer);
  const put = (call: RecordedCall) => {
    const id = call.path.split("/").pop()!;
    if (!members.includes(id)) members.push(id);
    // A title write moves the order's token too, as the server does.
    v2Recorder.bump(call.path.replace(/\/items\/[^/]+$/, "/items/order"));
  };
  v2Recorder.answer("PUT /api/v2/collections/{id}/items/{item_id}", put);
  v2Recorder.answer("PUT /api/v2/admin/collections/{id}/items/{item_id}", put);
  v2Recorder.answer("DELETE /api/v2/collections/{id}/items/{item_id}", (call: RecordedCall) => {
    members = members.filter((id) => id !== call.path.split("/").pop());
  });
  v2Recorder.answer("PUT /api/v2/collections/{id}/items/order", (call: RecordedCall) => {
    members = (call.body as { ordered_ids: string[] }).ordered_ids;
  });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const writes = () => v2Recorder.writes();
const search = () => screen.findByRole("combobox", { name: /Add a title/ });

async function addTitle(query: string, title: string) {
  fireEvent.change(await search(), { target: { value: query } });
  const option = await screen.findByRole("option", { name: new RegExp(`^${title}.*Add$`) });
  fireEvent.click(option);
}

async function save() {
  fireEvent.click(within(saveBar()).getByRole("button", { name: /^(Save|Try again)$/ }));
}

function patches() {
  return writes().filter((call) => call.operation.startsWith("PATCH"));
}

describe("titles save as you change them", () => {
  it("waits for a title still being added before Save leaves, and stays when it fails", async () => {
    let refuse: ((error: Error) => void) | undefined;
    v2Recorder.answer(
      "PUT /api/v2/collections/{id}/items/{item_id}",
      () =>
        new Promise((_, reject) => {
          refuse = reject;
        }),
    );
    const router = showEditorPage("/collections/c1/edit");
    fireEvent.change(await nameField(), { target: { value: "Renamed" } });
    await addTitle("alien", "Alien");
    await waitFor(() => expect(refuse).toBeDefined());
    await save();
    await waitFor(() => expect(patches()).toHaveLength(1));
    await waitFor(() =>
      expect(screen.queryByRole("region", { name: "Unsaved changes" })).toBeNull(),
    );
    expect(router.state.location.pathname).toBe("/collections/c1/edit");
    act(() => refuse!(new Error("Not available")));
    expect(await screen.findByText(/Couldn't add Alien/)).toBeTruthy();
    expect(router.state.location.pathname).toBe("/collections/c1/edit");
  });
});

describe("creating a Manual collection", () => {
  beforeEach(() => {
    members = [];
  });

  it("keeps titles that couldn't be added marked, and tries them again", async () => {
    let refuse = true;
    v2Recorder.answer("PUT /api/v2/collections/{id}/items/{item_id}", (call: RecordedCall) => {
      const id = call.path.split("/").pop()!;
      if (refuse && id === ALIEN.content_id) throw new Error("Not available");
      if (!members.includes(id)) members.push(id);
    });
    const router = showEditorPage("/collections/new?type=manual");
    await addTitle("heat", "Heat");
    await addTitle("alien", "Alien");
    const name = await nameField();
    fireEvent.change(name, { target: { value: "Rainy days" } });
    fireEvent.click(screen.getByRole("button", { name: "Create collection" }));
    await waitFor(() => expect(router.state.location.pathname).toBe("/collections/c1/edit"));
    // The same page carries on: no discard prompt, the same Name field, focus in the title search.
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(await nameField()).toBe(name);
    await waitFor(() =>
      expect(document.activeElement).toBe(screen.getByRole("combobox", { name: /Add a title/ })),
    );
    const notice = await screen.findByText("Created, but couldn't add 1 title");
    expect(screen.getByText("Couldn't add")).toBeTruthy();
    refuse = false;
    fireEvent.click(within(notice.parentElement!).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(screen.queryByText("Created, but couldn't add 1 title")).toBeNull());
    const adds = v2Recorder.callsOf("PUT /api/v2/collections/{id}/items/{item_id}");
    expect(adds.map((call) => [call.path.split("/").pop(), call.body])).toEqual([
      [HEAT.content_id, { position: 0 }],
      [ALIEN.content_id, { position: 1 }],
      [ALIEN.content_id, { position: 1 }],
    ]);
  });
});

describe("saving when the collection changed elsewhere", () => {
  function changedElsewhere(fields: Partial<typeof adminCollection>) {
    v2Recorder.answer("GET /api/v2/admin/collections/{id}", { ...adminCollection, ...fields });
    v2Recorder.bump("/api/v2/admin/collections/c1");
  }

  it("asks about a field both sides changed: Keep mine saves mine", async () => {
    const router = showEditorPage("/admin/collections/c1/edit?libraryId=1");
    fireEvent.change(await nameField(), { target: { value: "Mine" } });
    changedElsewhere({ title: "Theirs" });
    await save();
    const banner = await screen.findByRole("alert", { name: "" });
    expect(banner).toHaveTextContent("This collection changed since you opened it.");
    expect(banner).toHaveTextContent("Name changed in both places.");
    expect(patches()).toHaveLength(1);
    // The conflict keeps the editor open with its banner.
    expect(router.state.location.pathname).toBe("/admin/collections/c1/edit");
    fireEvent.click(within(banner).getByRole("button", { name: "Keep mine" }));
    await save();
    await waitFor(() => expect(patches()).toHaveLength(2));
    expect(patches()[1]!.body).toMatchObject({ title: "Mine" });
    expect(patches()[1]!.headers["If-Match"]).toBe('"/api/v2/admin/collections/c1#2"');
    await waitFor(() => expect(router.state.location.pathname).toBe("/admin/collections"));
  });
});
