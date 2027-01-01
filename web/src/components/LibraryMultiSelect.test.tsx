// @vitest-environment jsdom
import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";

import { stubRadixDom } from "@/pages/adminPage.test-support";

import LibraryMultiSelect from "./LibraryMultiSelect";

const MOVIES = { id: 1, name: "Movies" };

beforeEach(stubRadixDom);

function open(libraries: Array<{ id: number; name: string }>, value: number[]) {
  const onChange = vi.fn();
  render(<LibraryMultiSelect libraries={libraries} value={value} onChange={onChange} />);
  fireEvent.pointerDown(screen.getByRole("button"), { button: 0 });
  return onChange;
}

it("lets a picked library that no longer exists be unticked, and keeps it until then", () => {
  const onChange = open([MOVIES, { id: 3, name: "TV" }], [2, 1]);
  fireEvent.click(screen.getByRole("menuitemcheckbox", { name: "TV" }));
  expect(onChange).toHaveBeenLastCalledWith([2, 1, 3]);
  fireEvent.click(screen.getByRole("menuitemcheckbox", { name: /unavailable library/ }));
  expect(onChange).toHaveBeenLastCalledWith([1]);
});

it("calls no library unavailable before the list has loaded", () => {
  open([], [2]);
  expect(screen.queryByRole("menuitemcheckbox")).toBeNull();
  expect(screen.getByText("1 library")).toBeInTheDocument();
});
