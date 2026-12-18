import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";

import { RoutingModeChoice } from "./RequestRoutingMode";

it("keeps unavailable Standard routing blocked until the server permits the switch", async () => {
  const user = userEvent.setup();
  const onChange = vi.fn();
  const choice = (reason?: string) => (
    <RoutingModeChoice
      routing={{ mode: "advanced", standard: [], etag: "1", standard_unavailable_reason: reason }}
      pending={false}
      onChange={onChange}
    />
  );
  const { rerender } = render(choice("Two movie servers"));
  await user.click(screen.getByRole("button", { name: /Advanced/ }));
  const standard = screen.getByRole("menuitemradio", { name: /Standard/ });
  expect(standard).toHaveAttribute("aria-disabled", "true");
  expect(screen.getByText(/Two movie servers/)).toBeVisible();
  await user.keyboard("{Escape}");
  expect(onChange).not.toHaveBeenCalled();

  rerender(choice());
  await user.click(screen.getByRole("button", { name: /Advanced/ }));
  await user.click(screen.getByRole("menuitemradio", { name: /Standard/ }));
  expect(onChange).toHaveBeenCalledExactlyOnceWith("standard");
});
