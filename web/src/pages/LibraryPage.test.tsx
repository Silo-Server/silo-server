import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, expect, it, vi } from "vitest";

import LibraryPage from "./LibraryPage";

const saved = vi.hoisted(() => ({ search: "", save: vi.fn(() => Promise.resolve()) }));
vi.mock("@/hooks/queries/libraryPageState", () => ({
  libraryPageStateWriteRetryDelay: () => null,
  useLibraryPageStatePreference: () => ({
    ownerKey: "p",
    isLoading: false,
    rememberEnabled: true,
    preference: { libraries: { "1": { search: saved.search } } },
    saveLibrarySearch: saved.save,
  }),
}));
vi.mock("@/hooks/queries/libraries", () => ({
  useUserLibraries: () => ({
    data: [{ id: 1, name: "Books", type: "books", book_formats: ["audiobook", "ebook"] }],
    isLoading: false,
  }),
}));
vi.mock("@/hooks/queries/sections", () => ({ useLibraryLayout: () => ({}) }));
vi.mock("@/hooks/queries/shuffles", () => ({ useStartShuffle: () => ({}) }));
vi.mock("./LibraryRecommended", () => ({ default: () => null }));
vi.mock("./LibraryBrowse", () => ({ default: () => null }));
vi.mock("./LibraryCollections", () => ({ default: () => null }));

afterEach(cleanup);

function openLibrary(search: string) {
  const router = createMemoryRouter([{ path: "/library/:libraryId", element: <LibraryPage /> }], {
    initialEntries: [`/library/1${search}`],
  });
  render(<RouterProvider router={router} />);
  return router;
}

// Home and all formats are the empty address, which is also that of a first visit.
it.each([
  ["?tab=library", "tab", "Home"],
  ["?format=ebook", "radio", "All"],
])("keeps the choice made on a page opened at %s", async (search, role, name) => {
  saved.search = search.slice(1);
  const router = openLibrary(search);
  const [choice] = await screen.findAllByRole(role, { name });
  fireEvent.mouseDown(choice!);
  fireEvent.click(choice!);
  await waitFor(() => expect(router.state.location.search).toBe(""));
  // The saved address would be back by the next render.
  await waitFor(() => expect(choice!.getAttribute("data-state")).toMatch(/active|checked/));
  expect(router.state.location.search).toBe("");
});

it("still saves a choice after it restored an address that an older version wrote", async () => {
  // Ebooks have no list of narrators any more.
  saved.search = "tab=library&type=narrators&format=ebook";
  const router = openLibrary("");
  await waitFor(() => expect(router.state.location.search).toBe("?tab=library&format=ebook"));
  const [audiobooks] = await screen.findAllByRole("radio", { name: "Audiobooks" });
  fireEvent.click(audiobooks!);
  await waitFor(() =>
    expect(saved.save).toHaveBeenLastCalledWith(1, "tab=library&format=audiobook"),
  );
});
