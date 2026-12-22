import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";

import { AccountStep } from "./AccountStep";

const setupInitialUser = vi.fn();
vi.mock("../WizardContext", () => ({
  useWizardContext: () => ({
    user: null,
    profile: null,
    profiles: [],
    profilesLoaded: false,
    profilesNeedPin: false,
    profilesError: null,
    retryProfiles: vi.fn(),
    selectProfile: vi.fn(),
    setupInitialUser,
    setSummary: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/account", () => ({
  usePasswordPolicy: () => ({
    minimum_length: 8,
    maximum_bytes: 72,
    require_uppercase: false,
    require_special: false,
  }),
}));

afterEach(() => {
  cleanup();
  setupInitialUser.mockReset();
});

function fill(password: string, confirmation = password) {
  fireEvent.change(screen.getByLabelText("Username"), { target: { value: "admin" } });
  fireEvent.change(screen.getByLabelText("Email"), { target: { value: "admin@example.test" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: password } });
  fireEvent.change(screen.getByLabelText("Confirm password"), { target: { value: confirmation } });
}

function send() {
  fireEvent.submit(screen.getByRole("button", { name: "Create account" }).closest("form")!);
}

it("ties a refused password to its field until the password changes", () => {
  render(<AccountStep />);
  const password = screen.getByLabelText("Password");
  const confirmation = screen.getByLabelText("Confirm password");
  fill("short");
  send();

  expect(password).toHaveAttribute("aria-invalid", "true");
  expect(password).toHaveAccessibleDescription(
    expect.stringContaining("Use at least 8 characters."),
  );
  expect(confirmation).not.toHaveAttribute("aria-invalid");

  fireEvent.change(password, { target: { value: "shorter" } });
  expect(password).not.toHaveAttribute("aria-invalid");
  expect(screen.queryByText("Use at least 8 characters.")).not.toBeInTheDocument();

  // A mismatch can be corrected from the password field too.
  fill("long enough", "long enougj");
  send();
  expect(confirmation).toHaveAttribute("aria-invalid", "true");
  fireEvent.change(password, { target: { value: "long enougj" } });
  expect(confirmation).not.toHaveAttribute("aria-invalid");
  expect(setupInitialUser).not.toHaveBeenCalled();
});

it("marks the password the server refused", async () => {
  const refused = v2Problem(422, "validation_failed", "The request did not pass validation.");
  refused.problem.errors = [
    { location: "body.password", code: "invalid", detail: "Include at least one capital letter." },
  ];
  setupInitialUser.mockRejectedValueOnce(refused);
  render(<AccountStep />);
  const password = screen.getByLabelText("Password");
  fill("long enough");
  send();

  expect(await screen.findByText("Include at least one capital letter.")).toBeInTheDocument();
  expect(password).toHaveAttribute("aria-invalid", "true");
  expect(password).toHaveAccessibleDescription(
    expect.stringContaining("Include at least one capital letter."),
  );
});
