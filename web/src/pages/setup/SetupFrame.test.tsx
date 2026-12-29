import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createPortal } from "react-dom";
import { expect, it, vi } from "vitest";

import { SetupForm } from "./SetupFrame";

it("isn't submitted by a form in a dialog opened from it", async () => {
  const onSubmit = vi.fn();
  const inner = vi.fn((event: React.FormEvent) => event.preventDefault());
  render(
    <SetupForm busy={false} onSubmit={onSubmit} actions={<button>Finish</button>}>
      {createPortal(
        <form onSubmit={inner}>
          <button>Connect</button>
        </form>,
        document.body,
      )}
    </SetupForm>,
  );
  await userEvent.click(screen.getByRole("button", { name: "Connect" }));
  expect(inner).toHaveBeenCalled();
  expect(onSubmit).not.toHaveBeenCalled();
  await userEvent.click(screen.getByRole("button", { name: "Finish" }));
  expect(onSubmit).toHaveBeenCalledOnce();
});
