// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it } from "vitest";

import { stubRadixDom } from "@/pages/adminPage.test-support";

import { useHeldRefresh, type HeldState } from "./HeldRefresh";

beforeEach(stubRadixDom);
afterEach(cleanup);

function Harness({ held }: { held?: HeldState }) {
  const { panel, dialog } = useHeldRefresh(held, false, () => {}, false);
  return (
    <>
      {panel ? (
        <button type="button" onClick={panel.onApply}>
          ask
        </button>
      ) : null}
      {dialog}
    </>
  );
}

const held: HeldState = {
  code: "shrank",
  from: 200,
  to: 20,
  absent: 180,
  new: 0,
  since: "2026-01-02T09:00:00.000Z",
};

// A hold that clears while its confirmation is open ends the question: a
// later hold on the same page does not open it unasked.
it("does not reopen the confirmation for a later hold", async () => {
  const view = render(<Harness held={held} />);
  fireEvent.click(screen.getByRole("button", { name: "ask" }));
  expect(await screen.findByRole("alertdialog")).toBeVisible();
  view.rerender(<Harness />);
  expect(screen.queryByRole("alertdialog")).toBeNull();
  view.rerender(<Harness held={held} />);
  expect(screen.queryByRole("alertdialog")).toBeNull();
});
