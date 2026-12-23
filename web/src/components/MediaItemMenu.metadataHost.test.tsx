import { useContext, useState } from "react";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, useNavigate } from "react-router";
import { expect, it, vi } from "vitest";
import { MetadataActionProvider } from "./MediaItemMenu";
import { MetadataActionContext } from "./metadataActionContext";

vi.mock("@/components/admin/libraries/metadata/ItemMetadataDialog", () => ({
  default: ({ item }: { item: { title: string } }) => (
    <input aria-label="Title" defaultValue={item.title} />
  ),
}));

const match = vi.hoisted(() => ({ close: [] as (() => void)[] }));

vi.mock("@/components/MatchItemDialog", () => ({
  default: ({ onOpenChange }: { onOpenChange: (open: boolean) => void }) => {
    match.close.push(() => onOpenChange(false));
    return <button onClick={() => onOpenChange(false)}>close match</button>;
  },
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  useFreshCatalogItemDetail: (id: string) => ({
    item: { content_id: id, type: "movie", title: "Silo" },
    error: null,
  }),
}));

function Card() {
  const open = useContext(MetadataActionContext);
  return (
    <>
      <button onClick={() => open({ action: "edit", contentId: "movie-1" })}>edit</button>
      <button onClick={() => open({ action: "match", contentId: "movie-2" })}>match</button>
    </>
  );
}

function Page() {
  // Lists key a card by its position, so a new title ahead of it remounts it.
  const [index, setIndex] = useState(0);
  const navigate = useNavigate();
  return (
    <>
      <Card key={`movie-1-${index}`} />
      <button onClick={() => setIndex(1)}>shift</button>
      <button onClick={() => navigate("/?tab=browse")}>tab</button>
      <button onClick={() => navigate("/other")}>leave</button>
      <button onClick={() => navigate("/")}>return</button>
    </>
  );
}

function renderPage() {
  render(
    <MemoryRouter>
      <MetadataActionProvider>
        <Page />
      </MetadataActionProvider>
    </MemoryRouter>,
  );
}

it("keeps an open editor and its edits when the card moves, and closes it with the page", async () => {
  renderPage();
  fireEvent.click(screen.getByText("edit"));
  fireEvent.change(await screen.findByLabelText("Title"), { target: { value: "Draft" } });

  fireEvent.click(screen.getByText("shift"));
  fireEvent.click(screen.getByText("tab"));
  expect(screen.getByLabelText("Title")).toHaveValue("Draft");

  fireEvent.click(screen.getByText("leave"));
  expect(screen.queryByLabelText("Title")).not.toBeInTheDocument();
  fireEvent.click(screen.getByText("return"));
  expect(screen.queryByLabelText("Title")).not.toBeInTheDocument();
});

it("keeps the open editor when an earlier title's match finishes late", async () => {
  renderPage();
  fireEvent.click(screen.getByText("match"));
  fireEvent.click(await screen.findByText("close match"));
  fireEvent.click(screen.getByText("edit"));
  fireEvent.change(await screen.findByLabelText("Title"), { target: { value: "Draft" } });

  act(() => match.close.at(-1)?.());

  expect(screen.getByLabelText("Title")).toHaveValue("Draft");
});
