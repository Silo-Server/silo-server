import { beforeEach, afterEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { refusal } from "@/test/secondFactorProblem";
import InvitationsTab from "./InvitationsTab";
const mocks = vi.hoisted(() => ({
  create: vi.fn(),
  resend: vi.fn(),
  reset: vi.fn(),
  rows: [] as object[],
  groups: undefined as object[] | undefined,
}));
// The claim link box renders its URL folder by folder, so match its whole text.
function claimLinkText(url: string) {
  return (_: string, element: Element | null) =>
    element?.tagName === "CODE" && element.textContent === url;
}
function claimLink(url: string) {
  return screen.getByText(claimLinkText(url));
}
const row = {
  id: "7",
  email: "invitee@example.invalid",
  delivery: "email_sent",
  note: "",
  role: "user",
  status: "pending",
  created_at: "2026-01-01T00:00:00Z",
  expires_at: "2099-01-01T00:00:00Z",
};
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({}) }));
vi.mock("@/hooks/queries/admin/invitations", () => ({
  useInvitationCapabilities: () => ({
    data: {
      state: "available",
      default_profile: true,
      email_delivery: true,
    },
  }),
  useAdminInvitations: () => ({
    data: { pages: [{ items: mocks.rows }] },
    isError: false,
    error: null,
    restart: vi.fn(),
    hasNextPage: true,
    fetchNextPage: vi.fn(),
  }),
  useCreateInvitation: () => ({ mutateAsync: mocks.create, reset: mocks.reset }),
  useResendInvitation: () => ({ mutateAsync: mocks.resend, reset: mocks.reset }),
  useRevokeInvitation: () => ({ mutateAsync: vi.fn(), reset: mocks.reset }),
}));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({
    data: { "server.public_url": "https://media.example.test" },
  }),
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  useAccessGroups: () => ({ data: mocks.groups }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({ useAdminLibraries: () => ({ data: [] }) }));
// The viewer is the server Owner, who may invite an admin.
vi.mock("@/hooks/queries/admin/users", () => ({ useViewerIsOwner: () => true }));
beforeEach(() => {
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.clearAllMocks();
  mocks.rows = [row];
  mocks.groups = [];
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});
it("keeps a one-time link after clipboard failure, resets mutation state, and disposes on scope change", async () => {
  mocks.resend.mockResolvedValue({
    invitation: row,
    claim_url: "https://example.invalid/invite/one-time",
    delivery_status: "failed_or_unknown",
  });
  Object.defineProperty(navigator, "clipboard", {
    configurable: true,
    value: { writeText: vi.fn().mockRejectedValue(new Error("denied")) },
  });
  const view = render(<InvitationsTab />, { wrapper: MemoryRouter });
  fireEvent.click(screen.getByTitle("Email a new link"));
  expect(
    await screen.findByText(/email delivery failed or couldn’t be confirmed/),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Copy link" }));
  expect(await screen.findByText(/Could not copy/)).toBeInTheDocument();
  expect(claimLink("https://example.invalid/invite/one-time")).toBeInTheDocument();
  expect(mocks.reset).toHaveBeenCalled();
  setProfileId("other");
  view.rerender(<InvitationsTab />);
  expect(
    screen.queryByText(claimLinkText("https://example.invalid/invite/one-time")),
  ).not.toBeInTheDocument();
});
it("blocks synchronous double submit and dismissal until delivery resolves", async () => {
  let resolve!: (value: unknown) => void;
  mocks.create.mockImplementation(
    () =>
      new Promise((r) => {
        resolve = r;
      }),
  );
  render(<InvitationsTab />, { wrapper: MemoryRouter });
  fireEvent.click(screen.getByRole("button", { name: "Invite someone" }));
  fireEvent.change(screen.getByLabelText("Email address"), { target: { value: row.email } });
  const submit = screen.getByRole("button", { name: "Send invitation" });
  fireEvent.click(submit);
  fireEvent.click(submit);
  expect(mocks.create).toHaveBeenCalledTimes(1);
  fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
  expect(screen.getByRole("dialog")).toBeInTheDocument();
  await act(async () =>
    resolve({
      invitation: row,
      claim_url: "https://example.invalid/invite/created",
      delivery_status: "not_configured",
    }),
  );
  expect(await screen.findByText(/share this link yourself/)).toBeInTheDocument();
});
it("names an invitation's access group and calls it default only when that is known", () => {
  mocks.groups = [
    { id: 1, name: "Everyone", is_default: true },
    { id: 2, name: "Guests", is_default: false },
  ];
  mocks.rows = [
    { ...row, id: "1", email: "named@example.invalid", access_group_id: "2" },
    { ...row, id: "2", email: "none@example.invalid" },
    { ...row, id: "3", email: "unlisted@example.invalid", access_group_id: "9" },
    { ...row, id: "4", email: "admin@example.invalid", role: "admin" },
    // Deleting the group of a used invitation clears it.
    { ...row, id: "5", email: "used@example.invalid", status: "accepted" },
  ];
  const view = render(<InvitationsTab />, { wrapper: MemoryRouter });
  const column = screen
    .getAllByRole("columnheader")
    .findIndex((header) => header.textContent === "Access group");
  const groups = () =>
    screen
      .getAllByRole("row")
      .slice(1)
      .map((line) => within(line).getAllByRole("cell")[column]?.textContent);
  expect(groups()).toEqual(["Guests", "Everyone (default)", "Unknown group", "—", "—"]);
  // A failed load leaves no list to read a name from.
  mocks.groups = undefined;
  view.rerender(<InvitationsTab />);
  expect(groups()).toEqual(["Unknown group", "—", "Unknown group", "—", "—"]);
});

it("asks for no reload when the person closed the code dialog, since nothing was sent", async () => {
  const closed = refusal(403, "recent_second_factor_required");
  closed.message = "Nothing was changed, because no code was entered.";
  mocks.create.mockRejectedValue(closed);
  mocks.resend.mockRejectedValue(closed);
  render(<InvitationsTab />, { wrapper: MemoryRouter });
  fireEvent.click(screen.getByTitle("Email a new link"));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  fireEvent.click(screen.getByRole("button", { name: "Invite someone" }));
  fireEvent.change(screen.getByLabelText("Email address"), { target: { value: row.email } });
  fireEvent.click(screen.getByRole("button", { name: "Send invitation" }));
  expect(await screen.findByText(/^Nothing was changed/)).toHaveAttribute("role", "status");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(screen.queryByRole("button", { name: "Reload history" })).toBeNull();
  expect(screen.getByRole("button", { name: "Send invitation" })).toBeEnabled();
});
