import { useState } from "react";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";
import type { HomeRow } from "@/lib/homeRows/types";
import { HomeLibrariesDialog } from "./HomeLibrariesDialog";

const row = (title: string, overrides: Partial<HomeRow> = {}): HomeRow => ({
  id: title,
  title,
  sectionType: "recently_added",
  config: {},
  itemLimit: 20,
  hero: false,
  shown: true,
  own: false,
  ...overrides,
});

it("names the shown rows that would have nothing left, and never saves an empty Home", async () => {
  const user = userEvent.setup();
  const onSave = vi.fn();
  render(
    <HomeLibrariesDialog
      libraries={[
        { id: 1, name: "Movies" },
        { id: 2, name: "Anime" },
      ]}
      // Library 9 is one this profile can't open right now.
      excludedIds={[9]}
      rows={[
        row("New anime", { config: { filter_library_id: 2 } }),
        row("Not Movies", { config: { library_choice: { mode: "except", library_ids: [1] } } }),
        row("Hidden anime", { shown: false, config: { filter_library_id: 2 } }),
        row("Anime collections", {
          sectionType: "collection_posters",
          config: { library_ids: [2] },
        }),
        row("Everything"),
      ]}
      busy={false}
      onSave={onSave}
      onClose={() => {}}
    />,
  );
  const save = screen.getByRole("button", { name: "Save" });

  await user.click(screen.getByRole("checkbox", { name: "Anime" }));
  expect(screen.getByText(/New anime and Not Movies\. They have/)).toBeInTheDocument();

  await user.click(screen.getByRole("checkbox", { name: "Movies" }));
  expect(save).toBeDisabled();

  await user.click(screen.getByRole("checkbox", { name: "Movies" }));
  await user.click(save);
  expect(onSave).toHaveBeenCalledWith([9, 2]);
});

it("warns about rows whose media type no library left can hold", async () => {
  const user = userEvent.setup();
  render(
    <HomeLibrariesDialog
      libraries={[
        { id: 1, name: "Movies", type: "movies" },
        { id: 2, name: "TV Shows", type: "tv" },
      ]}
      excludedIds={[]}
      rows={[
        row("New shows", { config: { media_scope: "series" } }),
        row("New movies", { config: { media_scope: "movie" } }),
        row("Out of reach", { config: { library_choice: { mode: "only", library_ids: [9] } } }),
      ]}
      busy={false}
      onSave={() => {}}
      onClose={() => {}}
    />,
  );
  await user.click(screen.getByRole("checkbox", { name: "TV Shows" }));
  expect(screen.getByText(/It has nothing else to show/)).toHaveTextContent(/^New shows\./);
});

it("sends one save for a double click, and lets a failed one be tried again", async () => {
  const user = userEvent.setup();
  const onSave = vi.fn();
  const dialog = (busy: boolean) => (
    <HomeLibrariesDialog
      libraries={[{ id: 1, name: "Movies" }]}
      excludedIds={[]}
      rows={[]}
      busy={busy}
      onSave={onSave}
      onClose={() => {}}
    />
  );
  const { rerender } = render(dialog(false));
  await user.dblClick(screen.getByRole("button", { name: "Save" }));
  expect(onSave).toHaveBeenCalledTimes(1);

  rerender(dialog(true));
  rerender(dialog(false));
  await user.click(screen.getByRole("button", { name: "Save" }));
  expect(onSave).toHaveBeenCalledTimes(2);
});

it("gives focus back to the button that opened it", async () => {
  const user = userEvent.setup();
  function Page() {
    const [open, setOpen] = useState(false);
    return (
      <>
        <button onClick={() => setOpen(true)}>Change</button>
        {open ? (
          <HomeLibrariesDialog
            libraries={[{ id: 1, name: "Movies" }]}
            excludedIds={[]}
            rows={[]}
            busy={false}
            onSave={() => {}}
            onClose={() => setOpen(false)}
          />
        ) : null}
      </>
    );
  }
  render(<Page />);
  await user.click(screen.getByRole("button", { name: "Change" }));
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.getByRole("button", { name: "Change" })).toHaveFocus());
});
