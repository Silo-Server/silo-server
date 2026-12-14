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

it("requires a deliberate version choice and sends only the selected destination’s settings", async () => {
  const send = vi.fn().mockResolvedValue({});
  const load = async () => ({
    offer: "automatic",
    options: [],
    versions: [
      { version: "standard", offer: "standard-only", requires_approval: false, options: [] },
      {
        version: "uhd",
        offer: "uhd-only",
        requires_approval: true,
        options: [
          {
            key: "uhd-profile",
            label: "Profile",
            default: "4",
            choices: [{ value: "4", label: "Ultra" }],
          },
        ],
      },
      { version: "both", offer: "two", requires_approval: true, options: [] },
    ],
  });
  function Movie() {
    const prompt = useRequestOptionPrompt();
    return (
      <>
        <button
          onClick={() => void prompt.start({ title: "Movie", chooseVersion: true, load, send })}
        >
          Pick
        </button>
        <RequestOptionsDialog {...prompt} />
      </>
    );
  }
  render(<Movie />);
  fireEvent.click(screen.getByText("Pick"));
  fireEvent.click(await screen.findByRole("radio", { name: "4K" }));
  expect(screen.getByText("Ultra")).toBeVisible();
  expect(send).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("radio", { name: "Standard + 4K" }));
  expect(screen.queryByText("Ultra")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Request both versions" }));
  await waitFor(() =>
    expect(send).toHaveBeenCalledExactlyOnceWith({
      options: {},
      options_offer: "two",
      intent: { version: 1, selection: "both", offer: "two" },
    }),
  );
});

it("does not submit the automatic plan when a stale exact version disappears", async () => {
  const load = vi
    .fn()
    .mockResolvedValueOnce({
      offer: "automatic",
      options: [],
      versions: [{ version: "uhd", offer: "old", options: [], requires_approval: true }],
    })
    .mockResolvedValueOnce({ offer: "automatic", options: [] });
  const send = vi.fn().mockRejectedValue(
    new V2ProblemError("createRequest", {
      type: "https://siloserver.org/problems/validation_failed",
      title: "Invalid",
      instance: "/api/v2/requests",
      detail: "Expired",
      status: 422,
      errors: [{ location: "body.intent", code: "expired", detail: "Expired" }],
    }),
  );
  function Movie() {
    const prompt = useRequestOptionPrompt();
    return (
      <>
        <button
          onClick={() => void prompt.start({ title: "Movie", chooseVersion: true, load, send })}
        >
          Pick
        </button>
        <RequestOptionsDialog {...prompt} />
      </>
    );
  }
  render(<Movie />);
  fireEvent.click(screen.getByText("Pick"));
  fireEvent.click(await screen.findByRole("radio", { name: "4K" }));
  fireEvent.click(screen.getByRole("button", { name: "Request" }));
  expect(await screen.findByRole("alert")).toBeVisible();
  expect(screen.getByRole("button", { name: "Request" })).toBeDisabled();
  expect(send).toHaveBeenCalledTimes(1);
});

it("shows an exact choice for approval even when the provider has no editable fields", async () => {
  const load = async () => ({
    offer: "token",
    options: [],
    requested_version: "uhd",
    included_versions: ["standard"],
  });
  const send = vi.fn();
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  expect(await screen.findByText("4K")).toBeVisible();
  expect(screen.getByText(/Also included/)).toHaveTextContent("Standard");
  expect(send).not.toHaveBeenCalled();
});
