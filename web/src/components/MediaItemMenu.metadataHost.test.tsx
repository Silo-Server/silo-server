import { useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, useNavigate } from "react-router";
import { expect, it, vi } from "vitest";
import { WatchPlaybackControllerContext } from "@/playback/watchPlaybackContext";
import MediaItemMenu, { MetadataActionProvider } from "./MediaItemMenu";

vi.mock("@/lib/permissions", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/permissions")>()),
  canCurateMetadata: () => true,
}));

vi.mock("@/components/admin/libraries/metadata/ItemMetadataDialog", () => ({
  default: ({ item, libraryId }: { item: { title: string }; libraryId?: number }) => (
    <input aria-label={`Title in library ${libraryId}`} defaultValue={item.title} />
  ),
}));

const match = vi.hoisted(() => ({ close: [] as (() => void)[] }));

vi.mock("@/components/MatchItemDialog", () => ({
  default: ({ onOpenChange }: { onOpenChange: (open: boolean) => void }) => {
    match.close.push(() => onOpenChange(false));
    return <button onClick={() => onOpenChange(false)}>close match</button>;
  },
}));

vi.mock("@/hooks/queries/catalogRead", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/hooks/queries/catalogRead")>()),
  useFreshCatalogItemDetail: (id: string) => ({
    item: { content_id: id, type: "movie", title: "Silo" },
    error: null,
  }),
}));

function Page() {
  // Lists key a card by its position, so a new title ahead of it remounts it.
  const [index, setIndex] = useState(0);
  const navigate = useNavigate();
  return (
    <>
      <MediaItemMenu key={`movie-1-${index}`} contentId="movie-1" mediaType="movie" libraryId={7} />
      <button onClick={() => setIndex(1)}>shift</button>
      <button onClick={() => navigate("/?tab=browse")}>tab</button>
      <button onClick={() => navigate("/other")}>leave</button>
      <button onClick={() => navigate("/")}>return</button>
    </>
  );
}

function renderPage() {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <WatchPlaybackControllerContext value={{} as never}>
        <MemoryRouter>
          <MetadataActionProvider>
            <Page />
          </MetadataActionProvider>
        </MemoryRouter>
      </WatchPlaybackControllerContext>
    </QueryClientProvider>,
  );
}

async function choose(action: string) {
  fireEvent.click(screen.getByRole("button", { name: "More actions" }));
  fireEvent.click(await screen.findByRole("menuitem", { name: action }));
}

const title = () => screen.queryByLabelText("Title in library 7");

async function editTitle() {
  await choose("Edit Metadata");
  fireEvent.change(await screen.findByLabelText("Title in library 7"), {
    target: { value: "Draft" },
  });
}

it("keeps an open editor and its edits when the card moves, and closes it with the page", async () => {
  renderPage();
  await editTitle();

  fireEvent.click(screen.getByText("shift"));
  fireEvent.click(screen.getByText("tab"));
  expect(title()).toHaveValue("Draft");

  fireEvent.click(screen.getByText("leave"));
  expect(title()).not.toBeInTheDocument();
  fireEvent.click(screen.getByText("return"));
  expect(title()).not.toBeInTheDocument();
});

it("keeps the open editor when an earlier title's match finishes late", async () => {
  renderPage();
  await choose("Match Item");
  fireEvent.click(await screen.findByText("close match"));
  await editTitle();

  act(() => match.close.at(-1)?.());

  expect(title()).toHaveValue("Draft");
});
