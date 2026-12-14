import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { RequestOptionOffer, RequestOptionsToSend } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { useRequestOptionPrompt } from "@/hooks/useRequestOptionPrompt";
import { RequestOptionsDialog } from "./RequestOptionsDialog";

function Approval({
  load,
  send,
}: {
  load: () => Promise<RequestOptionOffer>;
  send: (chosen?: RequestOptionsToSend) => Promise<unknown>;
}) {
  const approval = useRequestOptionPrompt();
  return (
    <>
      <button onClick={() => void approval.start({ title: "Movie", load, send })}>Review</button>
      <RequestOptionsDialog {...approval} approve="Approve" />
    </>
  );
}

it("binds approval to the latest requester choices even with no editable fields", async () => {
  const load = vi
    .fn()
    .mockResolvedValueOnce({
      offer: "first",
      options: [],
      saved: [{ label: "Profile", value_label: "Balanced" }],
    })
    .mockResolvedValueOnce({
      offer: "next",
      options: [],
      saved: [{ label: "Profile", value_label: "High" }],
    });
  const send = vi
    .fn()
    .mockRejectedValueOnce(
      new V2ProblemError("approveRequest", {
        type: "https://siloserver.org/problems/validation_failed",
        title: "Invalid",
        instance: "/api/v2/admin/requests/123/approve",
        detail: "The settings changed.",
        status: 422,
        errors: [{ location: "body.options_offer", code: "expired", detail: "Expired" }],
      }),
    )
    .mockResolvedValueOnce({});
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  expect(await screen.findByText("Balanced")).toBeVisible();
  expect(send).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Approve"));
  expect(await screen.findByText("High")).toBeVisible();
  expect(screen.queryByText("Balanced")).toBeNull();
  expect(send).toHaveBeenCalledExactlyOnceWith({ options_offer: "first", options: {} });
  fireEvent.click(screen.getByText("Approve"));
  await waitFor(() =>
    expect(send).toHaveBeenLastCalledWith({ options_offer: "next", options: {} }),
  );
});

it("waits for explicit approval of changed defaults, even when no saved choices remain", async () => {
  const load = async () => ({ offer: "locked", options: [], saved: [], review_required: true });
  const send = vi.fn();
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  expect(await screen.findByRole("alert")).toBeVisible();
  expect(send).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Approve"));
  await waitFor(() =>
    expect(send).toHaveBeenCalledExactlyOnceWith({ options_offer: "locked", options: {} }),
  );
});

it("blocks approval while the requester needs to select a replacement", async () => {
  const load = async () => ({
    offer: "held",
    options: [],
    review_required: true,
    requester_reselection_required: true,
  });
  const send = vi.fn();
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  expect(await screen.findByRole("button", { name: "Approve" })).toBeDisabled();
  expect(screen.getByRole("alert")).toBeVisible();
  expect(send).not.toHaveBeenCalled();
});
