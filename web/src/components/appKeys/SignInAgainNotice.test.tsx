// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { SignInAgainNotice } from "./SignInAgainNotice";

afterEach(cleanup);

it.each([true, false])("keeps the current login while explaining renewal (%s)", (signInAgain) => {
  render(<SignInAgainNotice signInAgain={signInAgain} />);
  const message = screen.getByRole("status");
  expect(message).toHaveTextContent("Silo app");
  expect(message.textContent?.includes("private browser window")).toBe(signInAgain);
  expect(screen.queryByRole("button")).toBeNull();
  expect(screen.queryByRole("link")).toBeNull();
});
