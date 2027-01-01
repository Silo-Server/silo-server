// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { formatTime } from "@/lib/datetime";
import type { SecondFactorAnswer } from "@/lib/secondFactor";
import { refusal, refusedMember } from "@/test/secondFactorProblem";
import { SecondFactorStep } from "./SecondFactorStep";

afterEach(cleanup);

function mount(onAnswer: (answer: SecondFactorAnswer) => Promise<void>, methods?: string[]) {
  const onCancel = vi.fn();
  render(
    <SecondFactorStep
      methods={methods ?? ["totp", "recovery_code"]}
      onAnswer={onAnswer}
      onCancel={onCancel}
    />,
  );
  return { onCancel };
}
function answer(code: string, label = "6-digit code") {
  fireEvent.change(screen.getByLabelText(label), { target: { value: code } });
  fireEvent.submit(screen.getByLabelText(label).closest("form")!);
}

it.each([
  ["with a space, as apps show it", "123 456"],
  ["pasted with line breaks", "\n123-456 "],
  ["from an Arabic keyboard", "١٢٣٤٥٦"],
  ["from a Hindi keyboard", "१२३४५६"],
])("sends the plain digits of a code %s", async (_, typed) => {
  const onAnswer = vi.fn(async () => {});
  mount(onAnswer);
  answer(typed);
  await waitFor(() => expect(onAnswer).toHaveBeenCalledWith({ method: "totp", code: "123456" }));
});

it("asks for all six digits before it spends a try", () => {
  const onAnswer = vi.fn(async () => {});
  mount(onAnswer);
  answer("12345");
  expect(screen.getByRole("alert")).toHaveTextContent("Enter the 6 digits your app shows.");
  expect(onAnswer).not.toHaveBeenCalled();
});

it("says a code was wrong, and puts the person back in the field to replace it", async () => {
  mount(() => Promise.reject(refusedMember("body.code")));
  answer("111111");
  expect(await screen.findByRole("alert")).toHaveTextContent("That code didn’t work.");
  expect(screen.getByRole("alert")).toHaveTextContent("sets its date and time automatically");
  const field = screen.getByLabelText<HTMLInputElement>("6-digit code");
  expect(field).toHaveFocus();
  expect([field.selectionStart, field.selectionEnd]).toEqual([0, 6]);
  expect(field).toHaveAccessibleDescription(/That code didn’t work/);
});

it("says how long to wait after too many tries", async () => {
  mount(() => Promise.reject(refusal(429, "rate_limited", {}, 61)));
  answer("111111");
  const said = (await screen.findByRole("alert")).textContent;
  // Rounded up to a whole minute, so within two minutes of now.
  const times = [1, 2, 3].map((minutes) => formatTime(Date.now() + minutes * 60_000));
  expect(times.map((time) => `Too many tries. Try again at ${time}.`)).toContain(
    said?.replace(" If you saved recovery codes, one of them may still work.", ""),
  );
  expect(said).toContain("one of them may still work");
});

it("doesn't suggest a recovery code to someone who has none, and says who can help", async () => {
  mount(() => Promise.reject(refusal(429, "rate_limited", {}, 61)), ["totp"]);
  expect(screen.getByText(/Ask an administrator of this server/)).toHaveTextContent(
    "silo auth second-factor reset -user <name>",
  );
  answer("111111");
  expect(await screen.findByRole("alert")).not.toHaveTextContent("recovery");
});

it("sends one answer for an impatient double submit, and can be left meanwhile", async () => {
  const onAnswer = vi.fn(() => new Promise<void>(() => {}));
  const { onCancel } = mount(onAnswer);
  answer("123456");
  answer("123456");
  await waitFor(() => expect(screen.getByRole("button", { name: "Checking…" })).toBeDisabled());
  expect(onAnswer).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole("button", { name: "Back to sign-in" }));
  expect(onCancel).toHaveBeenCalledTimes(1);
});

it("switches to a recovery code and drops the wrong app code", async () => {
  const onAnswer = vi.fn<(answer: SecondFactorAnswer) => Promise<void>>();
  onAnswer.mockRejectedValueOnce(refusedMember("body.code"));
  onAnswer.mockResolvedValue();
  mount(onAnswer);
  answer("111111");
  await screen.findByRole("alert");
  fireEvent.click(screen.getByRole("button", { name: "Use a recovery code instead" }));
  expect(screen.queryByRole("alert")).toBeNull();
  expect(screen.getByLabelText("Recovery code")).toHaveValue("");
  expect(screen.getByLabelText("Recovery code")).toHaveFocus();
  answer("J4QK 7M2P-XA9D-3TBN", "Recovery code");
  await waitFor(() =>
    expect(onAnswer).toHaveBeenLastCalledWith({
      method: "recovery_code",
      code: "J4QK7M2PXA9D3TBN",
    }),
  );
});

it("offers a way out when the account needs a step this page doesn't know", () => {
  mount(async () => {}, ["passkey"]);
  expect(screen.getByRole("alert")).toHaveTextContent("Reload the page");
  expect(screen.queryByRole("textbox")).toBeNull();
  expect(screen.getByRole("button", { name: "Back to sign-in" })).toBeInTheDocument();
});
