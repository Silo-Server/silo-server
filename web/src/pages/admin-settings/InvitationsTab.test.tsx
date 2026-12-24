import { beforeEach, afterEach, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import InvitationsTab from "./InvitationsTab";
const mocks = vi.hoisted(() => ({
  create: vi.fn(),
  resend: vi.fn(),
  reset: vi.fn(),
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
    data: { pages: [{ items: [row] }] },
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
vi.mock("@/hooks/queries/admin/accessGroups", () => ({ useAccessGroups: () => ({ data: [] }) }));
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
