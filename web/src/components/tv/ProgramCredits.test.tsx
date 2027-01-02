// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";

import { ProgramCredits } from "./ProgramCredits";
import { ProgramChips } from "./ProgramFacts";

afterEach(cleanup);

it("lists a programme's credits closed, each role once with its names in the guide's order", () => {
  render(
    <ProgramCredits
      credits={[
        { role: "director", name: "Dee Rector" },
        { role: "actor", name: "Ann Actor" },
        { role: "actor", name: "Ben Player" },
      ]}
    />,
  );
  const credits = screen.getByTestId("program-credits");
  expect(credits).not.toHaveAttribute("open");
  expect(screen.getByText("Cast and crew")).toBeInTheDocument();
  const roles = [...credits.querySelectorAll("dt")].map((dt) => dt.textContent);
  const names = [...credits.querySelectorAll("dd")].map((dd) => dd.textContent);
  expect(roles).toEqual(["Director", "Cast"]);
  expect(names[0]).toBe("Dee Rector");
  expect(names[1]).toMatch(/^Ann Actor.+Ben Player$/);
});

it("shows nothing for a programme without credits, or with none this build can name", () => {
  const { container, rerender } = render(<ProgramCredits credits={undefined} />);
  expect(container).toBeEmptyDOMElement();
  rerender(<ProgramCredits credits={[{ role: "puppeteer" as "actor", name: "Pat Puppet" }]} />);
  expect(container).toBeEmptyDOMElement();
});

const slot = {
  start_at: "2026-12-08T20:00:00Z",
  end_at: "2026-12-08T22:00:00Z",
  rating: "",
  is_new: true,
};

it("marks a premiere instead of a first airing, and says the guide's star rating", () => {
  render(
    <ProgramChips
      program={{ ...slot, is_premiere: true, star_rating: "7.5/10" }}
      summary={undefined}
    />,
  );
  expect(screen.getByText("Premiere")).toBeInTheDocument();
  expect(screen.queryByText("New")).toBeNull();
  expect(screen.getByLabelText("Rated 7.5/10")).toHaveTextContent("7.5/10");
});

it("wraps a long name anywhere rather than past the panel's edge", () => {
  render(<ProgramCredits credits={[{ role: "actor", name: "A".repeat(120) }]} />);
  expect(screen.getByText("A".repeat(120)).className).toContain("[overflow-wrap:anywhere]");
});
