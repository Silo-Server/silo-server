import { act, renderHook, render } from "@testing-library/react";
import { expect, it } from "vitest";
import { useProblemPage } from "./useProblemPage";
import { ProblemPagination } from "./problemPagination";

it("resets only the narrowed table before querying and keeps its chosen page size", () => {
  const { result, rerender } = renderHook(
    (kind: string) => ({
      problems: useProblemPage(["30d", kind]),
      refusals: useProblemPage(["30d", "policy"]),
    }),
    { initialProps: "" },
  );
  act(() => result.current.problems.onPageSizeChange(25));
  act(() => {
    result.current.problems.onPageChange(3);
    result.current.refusals.onPageChange(2);
  });
  expect(result.current.problems.offset).toBe(75);
  rerender("failed_start");
  expect(result.current.problems).toMatchObject({ offset: 0, pageSize: 25 });
  expect(result.current.refusals.offset).toBe(20);
  rerender("");
  expect(result.current.problems.offset).toBe(0);
});
it("returns to the last available page if rolling data shrinks after refresh", () => {
  const { result } = renderHook(() => useProblemPage(["7d"]));
  act(() => result.current.onPageChange(3));
  render(<ProblemPagination pagination={result.current} total={21} />);
  expect(result.current.offset).toBe(20);
});
