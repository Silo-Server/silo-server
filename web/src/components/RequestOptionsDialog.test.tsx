import { RequestVersionDropdown } from "./RequestVersionDropdown";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useTitleRequestOptions } from "@/hooks/queries/useRequests";
import {
  act,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { RequestOptionOffer, RequestOptionsToSend } from "@/api/types";
import { AppIntlProvider, createAppIntl } from "@/i18n";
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

it("localizes built-in request labels without changing custom choices or approval tokens", async () => {
  const intl = createAppIntl("de", {
    "web.requests.options.qualityProfile": [{ type: 0, value: "Qualitätsprofil" }],
    "requests.plan.libraryFolder": [{ type: 0, value: "Bibliotheksordner" }],
    "requests.plan.folderNumber": [
      { type: 0, value: "Ordner " },
      { type: 1, value: "index" },
    ],
    "requests.plan.destinationNumber": [
      { type: 0, value: "Ziel " },
      { type: 1, value: "index" },
    ],
  });
  const load = async () => ({
    offer: "offer-token",
    saved: [
      { label: "Library folder", value_label: "Folder 12", destination: "Destination 2" },
      { label: "Custom profile", value_label: "Folder 3", destination: "Destination 3 backup" },
    ],
    options: [
      {
        key: "a",
        label: "Quality profile",
        default: "p",
        choices: [{ value: "p", label: "Folder 5" }],
      },
      {
        key: "b",
        label: "Library folder",
        destination: "Destination 1",
        default: "f",
        choices: [{ value: "f", label: "Folder 4" }],
      },
    ],
  });
  const send = vi.fn().mockResolvedValue({});
  render(
    <AppIntlProvider intl={intl}>
      <Approval load={load} send={send} />
    </AppIntlProvider>,
  );
  fireEvent.click(screen.getByText("Review"));
  await screen.findByRole("dialog");
  expect(screen.getByRole("combobox", { name: "Qualitätsprofil" })).toHaveTextContent("Folder 5");
  expect(screen.getByRole("combobox", { name: /^Bibliotheksordner\s*Ziel 1$/ })).toHaveTextContent(
    "Ordner 4",
  );
  expect(screen.getByText("Ordner 12")).toBeVisible();
  expect(screen.getByText(/Ziel 2/)).toBeVisible();
  expect(screen.getByText("Custom profile")).toBeVisible();
  expect(screen.getByText("Folder 3")).toBeVisible();
  expect(screen.getByText(/Destination 3 backup/)).toBeVisible();
  fireEvent.click(screen.getByText("Approve"));
  await waitFor(() =>
    expect(send).toHaveBeenCalledExactlyOnceWith({
      options_offer: "offer-token",
      options: { a: "p", b: "f" },
    }),
  );
});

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
      {
        version: "standard" as const,
        offer: "standard-only",
        requires_approval: false,
        options: [],
      },
      {
        version: "uhd" as const,
        offer: "uhd-only",
        includes: ["standard"],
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
      {
        version: "both" as const,
        offer: "two",
        requires_approval: true,
        profiles: [
          { version: "standard" as const, editable: true },
          { version: "uhd" as const, editable: false, label: "Ultra-HD" },
        ],
        options: [
          {
            key: "standard-profile",
            version: "standard" as const,
            label: "Quality profile",
            default: "hd",
            choices: [{ value: "hd", label: "HD-1080p" }],
          },
        ],
      },
    ],
  });
  function Movie() {
    const prompt = useRequestOptionPrompt();
    return (
      <>
        <button
          onClick={() => void prompt.start({ title: "Movie", action: "version", load, send })}
        >
          Pick
        </button>
        <RequestVersionDropdown {...prompt} />
      </>
    );
  }
  render(<Movie />);
  fireEvent.click(screen.getByText("Pick"));
  fireEvent.click(await screen.findByRole("radio", { name: "4K" }));
  expect(screen.getByText("Ultra")).toBeVisible();
  expect(screen.getByText(/Also included/)).toHaveTextContent("Standard");
  expect(send).not.toHaveBeenCalled();
  const picker = within(screen.getByRole("radiogroup", { name: "Choose a version" }));
  const current = picker.getByRole("radio", { name: "4K" });
  act(() => current.focus());
  fireEvent.keyDown(current, { key: "ArrowDown" });
  const both = picker.getByRole("radio", { name: "Standard + 4K" });
  // A fast key release can precede roving focus. Selection must follow focus either way.
  fireEvent.keyUp(current, { key: "ArrowDown" });
  await waitFor(() => expect(both).toHaveFocus());
  expect(both).toBeChecked();
  const first = picker.getByRole("radio", { name: "Standard" });
  for (const [start, key, destination] of [
    [both, "Home", first],
    [first, "End", both],
    [both, "PageUp", first],
    [first, "PageDown", both],
  ] as const) {
    fireEvent.keyDown(start, { key });
    fireEvent.keyUp(start, { key });
    await waitFor(() => expect(destination).toHaveFocus());
    expect(destination).toBeChecked();
  }
  expect(send).not.toHaveBeenCalled();
  expect(screen.queryByText("Ultra")).toBeNull();
  expect(screen.queryByText(/Also included/)).toBeNull();
  const standard = within(screen.getByRole("group", { name: "Standard" }));
  expect(standard.getByRole("combobox", { name: "Quality profile" })).toHaveTextContent("HD-1080p");
  const uhd = within(screen.getByRole("group", { name: "4K" }));
  expect(uhd.queryByRole("combobox")).toBeNull();
  expect(uhd.getByText("Ultra-HD")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Request both versions" }));
  await waitFor(() =>
    expect(send).toHaveBeenCalledExactlyOnceWith({
      options: { "standard-profile": "hd" },
      options_offer: "two",
      intent: { version: 1, selection: "both", offer: "two" },
    }),
  );
});

it("lets viewers customize an automatic movie request without an explicit version grant", async () => {
  const send = vi.fn();
  const offer = {
    offer: "automatic",
    options: [
      {
        key: "profile",
        label: "Quality profile",
        default: "hd",
        choices: [
          { value: "hd", label: "HD" },
          { value: "sd", label: "SD" },
        ],
      },
    ],
  };
  render(
    <RequestVersionDropdown
      prompt={{ submit: send, offer, title: "Movie", stale: false, chooseVersion: false }}
      busy={false}
    />,
  );
  expect(screen.getByRole("combobox", { name: "Quality profile" })).toHaveTextContent("HD");
  expect(send).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Request" }));
  expect(send).toHaveBeenCalledExactlyOnceWith({
    options: { profile: "hd" },
    options_offer: "automatic",
  });
});

it("does not submit the automatic plan when a stale exact version disappears", async () => {
  const load = vi
    .fn()
    .mockResolvedValueOnce({
      offer: "automatic",
      options: [],
      versions: [{ version: "uhd" as const, offer: "old", options: [], requires_approval: true }],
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
          onClick={() => void prompt.start({ title: "Movie", action: "version", load, send })}
        >
          Pick
        </button>
        <RequestVersionDropdown {...prompt} />
      </>
    );
  }
  render(<Movie />);
  fireEvent.click(screen.getByText("Pick"));
  fireEvent.click(await screen.findByRole("radio", { name: "4K" }));
  fireEvent.click(screen.getByRole("button", { name: "Request 4K" }));
  expect(await screen.findByRole("alert")).toBeVisible();
  expect(screen.getByRole("button", { name: "Request" })).toBeDisabled();
  expect(send).toHaveBeenCalledTimes(1);
});

it("shows an exact choice for approval even when the provider has no editable fields", async () => {
  const load = async () => ({
    offer: "token",
    options: [],
    requested_version: "uhd" as const,
    included_versions: ["standard"],
  });
  const send = vi.fn();
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  expect(await screen.findByText("4K")).toBeVisible();
  expect(screen.getByText(/Also included/)).toHaveTextContent("Standard");
  expect(send).not.toHaveBeenCalled();
});

it("requires review of a provider result even when there are no editable fields", async () => {
  const send = vi.fn().mockResolvedValue({});
  const load = async () => ({
    offer: "approval",
    options: [],
    result_labels: ["French dub", "Commentary"],
  });
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  expect(await screen.findByText("French dub")).toBeVisible();
  expect(screen.getByText(/Also included/)).toHaveTextContent("Commentary");
  expect(send).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Approve"));
  await waitFor(() =>
    expect(send).toHaveBeenCalledExactlyOnceWith({ options_offer: "approval", options: {} }),
  );
});

it("keeps locked profiles separate from editable folders and preserves unrelated saved choices", async () => {
  const load = async (): Promise<RequestOptionOffer> => ({
    offer: "approval",
    requested_version: "uhd",
    included_versions: ["standard"],
    profiles: [
      { version: "standard", editable: false, selected_by: "requester", label: "HD" },
      { version: "uhd", editable: false },
    ],
    saved: [
      { version: "standard", quality_profile: true, label: "Quality profile", value_label: "HD" },
      { version: "uhd", label: "Folder", value_label: "Family" },
    ],
    options: [
      {
        version: "standard",
        key: "folder",
        label: "Folder",
        default: "a",
        choices: [{ value: "a", label: "Cinema" }],
      },
    ],
  });
  const send = vi.fn();
  render(<Approval load={load} send={send} />);
  fireEvent.click(screen.getByText("Review"));
  const standard = within(await screen.findByRole("group", { name: "Standard" }));
  expect(screen.getAllByText("HD")).toHaveLength(1);
  expect(standard.getByText("HD")).toBeVisible();
  expect(standard.getByRole("combobox", { name: "Folder" })).toHaveTextContent("Cinema");
  expect(screen.getByText("Family")).toBeVisible();
  const uhd = within(screen.getByRole("group", { name: "4K" }));
  expect(uhd.getByText("Server default")).toBeVisible();
  fireEvent.click(screen.getByText("Approve"));
  await waitFor(() =>
    expect(send).toHaveBeenCalledExactlyOnceWith({
      options_offer: "approval",
      options: { folder: "a" },
    }),
  );
});

it("offers 4K when version choice is enabled and all profile and folder settings are locked", async () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.stubGlobal("fetch", async (input: RequestInfo | URL) => {
    const path = new URL(
      input instanceof Request ? input.url : String(input),
      "http://example.test",
    ).pathname;
    return Response.json(
      path.endsWith("/status")
        ? { request_versions_supported: true, request_options_supported: false }
        : {
            offer: "",
            options: [],
            versions: [
              {
                version: "uhd",
                offer: "only",
                options: [],
                requires_approval: true,
                includes: ["standard"],
              },
            ],
          },
    );
  });
  try {
    const { result } = renderHook(() => useTitleRequestOptions("movie", 42, undefined, true), {
      wrapper: ({ children }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    await waitFor(() => expect(result.current.offer?.versions?.[0]?.version).toBe("uhd"));
  } finally {
    vi.unstubAllGlobals();
    client.clear();
  }
});

it("hands only the version to the season picker without sending an unscoped request", () => {
  const submit = vi.fn();
  const onSeasons = vi.fn();
  const prompt = {
    submit,
    title: "Series",
    chooseVersion: true,
    stale: false,
    offer: {
      offer: "auto",
      options: [],
      versions: [
        {
          version: "uhd" as const,
          offer: "all-seasons",
          requires_approval: true,
          options: [
            { key: "profile", label: "Profile", choices: [{ value: "4", label: "Ultra" }] },
          ],
        },
      ],
    },
  };
  render(<RequestVersionDropdown prompt={prompt} busy={false} onSeasons={onSeasons} />);
  const next = screen.getByRole("button", { name: "Choose seasons" });
  expect(next).toBeDisabled();
  fireEvent.click(screen.getByRole("radio", { name: "4K" }));
  expect(screen.queryByRole("combobox")).toBeNull();
  expect(onSeasons).not.toHaveBeenCalled();
  fireEvent.click(next);
  expect(onSeasons).toHaveBeenCalledExactlyOnceWith("uhd");
  expect(submit).not.toHaveBeenCalled();
});

it("confirms a newly restricted single profile without asking the viewer to pick it again", () => {
  const submit = vi.fn();
  const offer = {
    offer: "updated",
    options: [
      {
        key: "profile",
        label: "Quality profile",
        single_profile: true,
        default: "hd",
        choices: [{ value: "hd", label: "HD-1080p" }],
      },
    ],
  };
  render(
    <RequestVersionDropdown prompt={{ submit, offer, title: "Movie", stale: true }} busy={false} />,
  );
  expect(screen.queryByRole("combobox")).toBeNull();
  expect(screen.getByText("HD-1080p")).toBeVisible();
  expect(submit).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Request" }));
  expect(submit).toHaveBeenCalledExactlyOnceWith({
    options: { profile: "hd" },
    options_offer: "updated",
  });
});
