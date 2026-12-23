import { useContext, useState } from "react";
import { fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, useNavigate } from "react-router";
import { expect, it, vi } from "vitest";
import { MetadataActionProvider } from "./MediaItemMenu";
import { MetadataActionContext } from "./metadataActionContext";

vi.mock("@/components/admin/libraries/metadata/ItemMetadataDialog", () => ({
  default: ({ item }: { item: { title: string } }) => (
    <input aria-label="Title" defaultValue={item.title} />
  ),
}));

vi.mock("@/hooks/queries/catalogRead", () => ({
  useFreshCatalogItemDetail: (id: string) => ({
    item: { content_id: id, type: "movie", title: "Silo" },
    error: null,
  }),
}));

function Card() {
  const open = useContext(MetadataActionContext);
  return <button onClick={() => open({ action: "edit", contentId: "movie-1" })}>edit</button>;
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

it("keeps an open editor and its edits when the card moves, and closes it with the page", async () => {
  render(
    <MemoryRouter>
      <MetadataActionProvider>
        <Page />
      </MetadataActionProvider>
    </MemoryRouter>,
  );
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
