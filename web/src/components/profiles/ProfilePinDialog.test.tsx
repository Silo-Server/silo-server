// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

import type { Profile } from "@/api/types";

import { ProfilePinDialog } from "./ProfilePinDialog";

afterEach(() => {
  cleanup();
});

const profile = { id: "profile-1", name: "Kid", has_pin: true } as Profile;

function renderDialog(verifyPin: (id: string, pin: string) => Promise<{ valid: boolean }>) {
  const onVerified = vi.fn();
  render(
    <ProfilePinDialog
      profile={profile}
      onClose={() => {}}
      onVerified={onVerified}
      verifyPin={verifyPin}
    />,
  );
  return { onVerified };
}

function submitPin(pin: string) {
  fireEvent.change(screen.getByLabelText("PIN"), { target: { value: pin } });
  fireEvent.click(screen.getByRole("button", { name: "Confirm" }));
}

describe("ProfilePinDialog", () => {
  it("ignores a check that finishes after the dialog was cancelled", async () => {
    let answer: (value: { valid: boolean; profile_token: string }) => void = () => {};
    const { onVerified } = renderDialog(
      () =>
        new Promise((resolve) => {
          answer = resolve;
        }),
    );
    submitPin("1234");
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    answer({ valid: true, profile_token: "late-token" });
    await waitFor(() => expect(screen.getByRole("button", { name: "Confirm" })).toBeTruthy());
    expect(onVerified).not.toHaveBeenCalled();
  });

  it("drops a previous profile’s check without unlocking or stalling the next one", async () => {
    type Answer = { valid: boolean; profile_token: string };
    const answers: ((value: Answer) => void)[] = [];
    const verifyPin = () => new Promise<Answer>((resolve) => answers.push(resolve));
    const onVerified = vi.fn();
    const prompt = (value: Profile) => (
      <ProfilePinDialog
        profile={value}
        description="Verify your PIN"
        onClose={() => {}}
        onVerified={onVerified}
        verifyPin={verifyPin}
      />
    );
    const view = render(prompt(profile));
    submitPin("1234");
    const next = { ...profile, id: "profile-2", name: "Other" };
    view.rerender(prompt(next));
    expect(screen.getByLabelText("PIN")).toHaveValue("");
    const confirm = screen.getByRole("button", { name: "Confirm" });
    submitPin("5678");
    await act(async () => answers[0]!({ valid: true, profile_token: "old" }));
    expect(onVerified).not.toHaveBeenCalled();
    expect(confirm).toBeDisabled();
    await act(async () => answers[1]!({ valid: true, profile_token: "current" }));
    expect(onVerified).toHaveBeenCalledExactlyOnceWith(next, "current");
    fireEvent.change(screen.getByLabelText("PIN"), { target: { value: "5678" } });
    expect(confirm).toBeEnabled();
  });
});
