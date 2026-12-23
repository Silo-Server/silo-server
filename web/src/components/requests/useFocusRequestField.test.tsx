import { useRef } from "react";
import { render, screen } from "@testing-library/react";
import { expect, it } from "vitest";

import { REQUEST_FIELD_ATTRIBUTE, useFocusRequestField } from "./useFocusRequestField";

function Form({ locked, refused }: { locked: boolean; refused?: string }) {
  const ref = useRef<HTMLDivElement>(null);
  const focusField = useFocusRequestField(ref, locked);
  return (
    <div ref={ref}>
      {["server", "folder"].map((id) => (
        <div key={id} {...{ [REQUEST_FIELD_ATTRIBUTE]: id }}>
          <button disabled={locked}>{id}</button>
        </div>
      ))}
      <span onClick={() => refused && focusField(refused)}>refuse</span>
    </div>
  );
}

it("waits for a refused field that is still locked by the save", () => {
  const { rerender } = render(<Form locked refused="folder" />);
  screen.getByText("refuse").click();
  rerender(<Form locked />);
  expect(document.body).toHaveFocus();
  rerender(<Form locked={false} />);
  expect(screen.getByRole("button", { name: "folder" })).toHaveFocus();
});
