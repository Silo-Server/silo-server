import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import type { AdminSession } from "@/api/types";
import { terminateAdminPlaybackSession } from "@/api/v2/adminPlaybackCommands";

import { AdminSessionActions } from "./AdminSessionActions";

vi.mock("@/api/v2/adminPlaybackCommands", () => ({
  captureAdminPlaybackCommandAuthority: vi.fn(),
  sendAdminPlaybackCommand: vi.fn(),
  terminateAdminPlaybackSession: vi.fn(),
}));

type Receipt = Awaited<ReturnType<typeof terminateAdminPlaybackSession>>;

const terminate = vi.mocked(terminateAdminPlaybackSession);
const session = { session_id: "s1", user_id: 7, username: "alex" } as AdminSession;

async function openReasonDialog() {
  const user = userEvent.setup();
  render(<AdminSessionActions session={session} />);
  const trigger = screen.getByRole("button");
  await user.click(trigger);
  await user.click(await screen.findByRole("menuitem", { name: "Terminate with reason…" }));
  const reason = await screen.findByRole("textbox", { name: "Reason" });
  await waitFor(() => expect(reason).toHaveFocus());
  return { user, trigger, reason, submit: screen.getByRole("button", { name: "Terminate" }) };
}

beforeEach(() => {
  terminate.mockReset();
});

it("keeps the reason after a failure, then sends it once and closes on success", async () => {
  const { user, trigger, reason, submit } = await openReasonDialog();
  expect(submit).toBeDisabled();

  terminate.mockRejectedValueOnce(new Error("offline"));
  await user.type(reason, " Server restart ");
  await user.click(submit);
  await waitFor(() => expect(submit).toBeEnabled());
  expect(reason).toHaveValue(" Server restart ");

  let answer!: (receipt: Receipt) => void;
  terminate.mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
  await user.dblClick(submit);
  await user.keyboard("{Escape}");
  expect(reason).toBeInTheDocument();
  expect(terminate).toHaveBeenCalledTimes(2);
  expect(terminate.mock.lastCall?.slice(0, 2)).toEqual(["s1", "Server restart"]);

  answer({ authority_revoked: true } as Receipt);
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  await waitFor(() => expect(trigger).toHaveFocus());
});

it("counts the reason limit in code points", async () => {
  const { user, reason, submit } = await openReasonDialog();
  await user.click(reason);
  await user.paste("😀".repeat(1024));
  expect(submit).toBeEnabled();
  await user.paste("😀");
  expect(submit).toBeDisabled();
});
