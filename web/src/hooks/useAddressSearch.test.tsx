// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, useLocation, useNavigate } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { useAddressSearch } from "./useAddressSearch";

vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "p-1" } }),
}));

beforeEach(() => void vi.useFakeTimers());
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

function Page() {
  const [search, setSearch] = useAddressSearch();
  const navigate = useNavigate();
  return (
    <>
      <input value={search} onChange={(event) => setSearch(event.target.value)} />
      <p data-testid="address">{useLocation().search}</p>
      <p data-testid="entry">{JSON.stringify(useLocation().state)}</p>
      <button type="button" onClick={() => navigate("/live?view=grid")}>
        Away
      </button>
      <button type="button" onClick={() => navigate(-1)}>
        Back
      </button>
    </>
  );
}
const box = () => screen.getByRole<HTMLInputElement>("textbox");
const type = (value: string) => fireEvent.change(box(), { target: { value } });
const wait = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
const open = (entry: string) =>
  render(
    <MemoryRouter initialEntries={["/", entry]}>
      <Page />
    </MemoryRouter>,
  );

it("puts what was typed in the address once typing pauses, and never takes back what was typed since", async () => {
  open("/live?group=News");
  type("harbour");
  await wait(249);
  expect(screen.getByTestId("address")).toHaveTextContent("?group=News");
  await wait(1);
  type("harbour tonight");
  expect(screen.getByTestId("address")).toHaveTextContent("?group=News&q=harbour");
  expect(box().value).toBe("harbour tonight");
  await wait(250);
  expect(screen.getByTestId("address")).toHaveTextContent("?group=News&q=harbour+tonight");
  type("");
  await wait(0);
  expect(screen.getByTestId("address")).toHaveTextContent("?group=News");
});

it("keeps what the page was told, and notes whose words these are", async () => {
  render(
    <MemoryRouter
      initialEntries={[{ pathname: "/live/watch/ch-1", state: { browse: "group=News" } }]}
    >
      <Page />
    </MemoryRouter>,
  );
  type("harbour");
  await wait(250);
  expect(screen.getByTestId("address")).toHaveTextContent("?q=harbour");
  expect(screen.getByTestId("entry")).toHaveTextContent('{"browse":"group=News","profile":"p-1"}');
});

it("is empty on another page of the guide, and is there again on the way back", async () => {
  open("/live");
  type("harbour");
  await wait(250);
  fireEvent.click(screen.getByRole("button", { name: "Away" }));
  await wait(500);
  expect(box().value).toBe("");
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  await wait(500);
  expect(box().value).toBe("harbour");
  expect(screen.getByTestId("address")).toHaveTextContent("?q=harbour");
});

it("starts from the address, no longer than the server takes", () => {
  open(`/live?q=${"a".repeat(300)}`);
  expect(box().value).toHaveLength(200);
});
