import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { homeRow } from "@/lib/homeRows/homeRow.test-support";
import type { RowDraft } from "@/lib/homeRows/rowDraft";
import type { HomeRow, HomeRowsAdapter, RowLibraries } from "@/lib/homeRows/types";
import { AddRowDialog } from "./AddRowDialog";

const LIBRARIES = [
  { id: 1, name: "Movies" },
  { id: 2, name: "TV Shows" },
  { id: 3, name: "4K Movies" },
];

const save = vi.fn<(draft: RowDraft) => void>();

function open(row: Partial<HomeRow>, rowLibraries?: RowLibraries) {
  const edited = homeRow({ title: "Top picks", ...row });
  const adapter = {
    surface: "profile",
    page: { kind: "home" },
    pages: [{ ref: { kind: "home" }, label: "Home" }],
    rows: [edited],
    capabilities: { draftPreview: false, libraryCopies: false },
    save: async (_session: unknown, draft: RowDraft) => save(draft),
    rowLibraries,
  } as unknown as HomeRowsAdapter;
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <AddRowDialog
          adapter={adapter}
          catalog={undefined}
          libraries={LIBRARIES}
          session={{ row: edited, token: edited, kindLocked: true }}
          onClose={() => {}}
          onSaved={() => {}}
        />
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

const saveButton = () => screen.getByRole("button", { name: "Save" });
const libraryBox = (name: RegExp) => screen.getByRole("checkbox", { name });

beforeEach(() => {
  save.mockClear();
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
});

describe("Edit row's libraries", () => {
  it("blocks a save that shows nothing, then saves the finished choice", async () => {
    const user = userEvent.setup();
    open({ config: { filter_library_ids: [1] } }, { libraries: LIBRARIES, homeExcluded: [] });
    expect(screen.getByRole("radio", { name: /Only these/ })).toBeChecked();

    await user.click(libraryBox(/^Movies/));
    expect(saveButton()).toBeDisabled();

    // Nothing ticked yet leaves nothing out.
    await user.click(screen.getByRole("radio", { name: /All except/ }));
    await user.click(saveButton());
    expect(save.mock.calls[0]![0].config).toEqual({ library_choice: { mode: "all" } });

    for (const { name } of LIBRARIES) await user.click(libraryBox(new RegExp(`^${name}`)));
    expect(saveButton()).toBeDisabled();

    await user.click(libraryBox(/^Movies/));
    await user.click(saveButton());
    expect(save.mock.calls[1]![0].config).toEqual({
      library_choice: { mode: "except", library_ids: [2, 3] },
    });
  });

  it("keeps a library left out of Home in the row's choice, and renames without touching it", async () => {
    const user = userEvent.setup();
    const config = { filter_library_ids: [3] };
    open({ config }, { libraries: LIBRARIES, homeExcluded: [3] });
    expect(libraryBox(/4K Movies.*Left out of Home/)).toBeDisabled();

    await user.type(screen.getByLabelText("Row name"), "!");
    await user.click(saveButton());
    expect(save.mock.calls[0]![0]).toMatchObject({ title: "Top picks!", config });

    await user.click(libraryBox(/^Movies/));
    await user.click(saveButton());
    expect(save.mock.calls[1]![0].config).toEqual({
      library_choice: { mode: "only", library_ids: [3, 1] },
    });
  });

  it("promises a kind control only on a row whose kind can change", () => {
    const rowLibraries = { libraries: LIBRARIES, homeExcluded: [] };
    open({ sectionType: "continue_watching", config: { continue_type: "reading" } }, rowLibraries);
    expect(screen.getByText(/You can change its libraries and name here/)).toBeInTheDocument();
    open({ sectionType: "continue_watching" }, rowLibraries);
    expect(screen.getByText(/You can change its kind, libraries and name/)).toBeInTheDocument();
  });

  it("gives rows of collections, and older servers, no library choice", () => {
    open({ sectionType: "collection_posters" }, { libraries: LIBRARIES, homeExcluded: [] });
    expect(screen.queryByRole("radio", { name: /All except/ })).toBeNull();
    open({ config: {} });
    expect(
      within(screen.getAllByRole("dialog").at(-1)!).queryByRole("radio", { name: /All except/ }),
    ).toBeNull();
  });
});
