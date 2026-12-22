import { useState } from "react";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";
import { homeRow } from "@/lib/homeRows/homeRow.test-support";
import type { HomeRow } from "@/lib/homeRows/types";
import { HomeLibrariesDialog } from "./HomeLibrariesDialog";

const row = (title: string, overrides: Partial<HomeRow> = {}) =>
  homeRow({ id: title, title, ...overrides });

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
        // Its library is gone for another reason, so this setting isn't blamed.
        row("Out of reach", { config: { library_choice: { mode: "only", library_ids: [9] } } }),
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
  expect(onSave).toHaveBeenCalledWith(
    new Map([
      [2, true],
      [1, false],
    ]),
    expect.any(Function),
  );
});

it("keeps what another tab saved while it was open", async () => {
  const user = userEvent.setup();
  const onSave = vi.fn();
  const dialog = (excludedIds: number[]) => (
    <HomeLibrariesDialog
      libraries={[
        { id: 1, name: "Movies" },
        { id: 2, name: "Anime" },
        { id: 3, name: "TV" },
      ]}
      excludedIds={excludedIds}
      rows={[]}
      busy={false}
      onSave={onSave}
      onClose={() => {}}
    />
  );
  const { rerender } = render(dialog([3]));
  await user.click(screen.getByRole("checkbox", { name: "Movies" }));
  await user.click(screen.getByRole("checkbox", { name: "TV" }));
  rerender(dialog([3, 2]));
  expect(screen.getByRole("checkbox", { name: "Anime" })).toBeChecked();
  await user.click(screen.getByRole("button", { name: "Save" }));
  expect(onSave).toHaveBeenCalledWith(
    new Map([
      [1, true],
      [3, false],
    ]),
    expect.any(Function),
  );
});

it("sends one save for a double click, and lets a failed one be tried again", async () => {
  const user = userEvent.setup();
  const onSave = vi.fn();
  render(
    <HomeLibrariesDialog
      libraries={[{ id: 1, name: "Movies" }]}
      excludedIds={[]}
      rows={[]}
      busy={false}
      onSave={onSave}
      onClose={() => {}}
    />,
  );
  await user.dblClick(screen.getByRole("button", { name: "Save" }));
  expect(onSave).toHaveBeenCalledTimes(1);

  onSave.mock.calls[0]![1]();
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
