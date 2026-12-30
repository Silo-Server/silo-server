import { fireEvent, render } from "@testing-library/react";
import { expect, it } from "vitest";

import { PosterWall } from "./PosterWall";

it("lets a slow poster finish, and tries a new address only when one fails", () => {
  // Every read of the titles signs the addresses again.
  const wall = (poster_url?: string) => (
    <PosterWall items={[{ content_id: "1", title: "Sintel", poster_url }]} arriving={false} />
  );
  const { container, rerender } = render(wall());
  const image = () => container.querySelector("img");
  expect(image()).toBeNull();
  rerender(wall("/poster?sig=1"));
  rerender(wall("/poster?sig=2"));
  expect(image()).toHaveAttribute("src", "/poster?sig=1");
  fireEvent.error(image()!);
  expect(image()).toHaveAttribute("src", "/poster?sig=2");
  fireEvent.error(image()!);
  expect(image()).toBeNull();
  rerender(wall("/poster?sig=3"));
  expect(image()).toHaveAttribute("src", "/poster?sig=3");
});
