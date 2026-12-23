// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { useNavigate } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setRefreshToken } from "@/api/client";
import { bodiesSentTo, json, openLink, renderRoutes } from "./authPage.test-support";
import InviteClaim from "./InviteClaim";
import { expectNoLinkCarrying } from "@/components/appKeys/codeLinkGuard.test-support";
import accepted from "../../../contracts/api/v2/fixtures/invitation_accepted.json";
import policyFixture from "../../../contracts/api/v2/fixtures/get_password_policy_ok.json";
const auth = vi.hoisted(() => ({ completeLogin: vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: null, loading: false, completeLogin: auth.completeLogin }),
}));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);
const invitation = {
  email: "invitee@example.test",
  server_name: "Test server",
  inviter_name: "Admin",
  expires_at: "2026-10-01T00:00:00.000Z",
  show_tour: false,
  acceptance_available: true,
  email_required: false,
  note: "",
  password_join: true,
  app_join: false,
};
const issuedCode = {
  code: "2t5oNw5THx0tyCc3SnhX0kz2PYJup7MIdr0Mmx9ps0o",
  expires_in: 600,
  server_address: "https://media.example.com",
  link_allowed: true,
};
const linkInvitation = { ...invitation, email: "", email_required: true, note: "For Sam" };
function posts() {
  return fetchMock.mock.calls.filter(([url]) => String(url).endsWith("/api/v2/invitations/accept"));
}
function problem(status: number) {
  return new Response(
    JSON.stringify({ type: "https://silo.example/problems/failure", title: "Failure", status }),
    { status, headers: { "Content-Type": "application/problem+json" } },
  );
}
let submit: () => Promise<Response>;
let appCode: () => Promise<Response>;
let lookup: () => Promise<Response>;
const fetchMock = vi.fn<typeof fetch>();
function Move() {
  const navigate = useNavigate();
  return <button onClick={() => navigate("/login")}>Leave invitation</button>;
}
function mount(link = "/invite#first-secret") {
  openLink(link);
  return renderRoutes(
    "/invite",
    {
      "/invite": <InviteClaim />,
      "/household-setup": <p>Household setup</p>,
      "/login": <p>Ordinary login</p>,
    },
    <Move />,
  );
}
async function fill() {
  await screen.findByLabelText("Email");
  fireEvent.change(screen.getByLabelText("Password", { exact: true }), {
    target: { value: "password123" },
  });
  fireEvent.change(screen.getByLabelText("Confirm password"), { target: { value: "password123" } });
}
function send() {
  fireEvent.submit(screen.getByRole("button", { name: "Create account" }).closest("form")!);
}
beforeEach(() => {
  setAccessToken(null);
  setRefreshToken("existing-refresh");
  submit = async () => json(accepted, 201);
  lookup = async () => json(invitation);
  appCode = async () => json(issuedCode);
  fetchMock.mockImplementation(async (url) => {
    if (String(url).endsWith("/accept")) return submit();
    if (String(url).endsWith("/app-code")) return appCode();
    if (String(url).endsWith("/capabilities"))
      return json({ revision: "1", state: "available", default_profile: true, profileless: true });
    if (String(url).endsWith("/auth/password-policy")) return json(policyFixture);
    return lookup();
  });
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
  setRefreshToken(null);
});
it("installs the nested v2 session and continues household setup", async () => {
  mount();
  await fill();
  expect(screen.queryByRole("button", { name: /Silo app/ })).toBeNull();
  expect(screen.getByLabelText("Email")).toBeDisabled();
  send();
  await screen.findByText("Household setup");
  expect(bodiesSentTo(fetchMock, "/api/v2/invitations/lookup")).toEqual([
    { token: "first-secret" },
  ]);
  expect(JSON.parse(String(posts()[0]![1]!.body))).toEqual({
    token: "first-secret",
    password: "password123",
  });
  // The token travels only in request bodies, and the address no longer has it.
  expect(fetchMock.mock.calls.some(([url]) => String(url).includes("first-secret"))).toBe(false);
  expect(window.location.href).not.toContain("first-secret");
  expect(auth.completeLogin).toHaveBeenCalledWith(
    expect.objectContaining({
      access_token: accepted.tokens.access_token,
      user: expect.objectContaining({ id: Number(accepted.tokens.user.id) }),
    }),
  );
});
it("does not refresh or replay a 401 accept and requires explicit reload before another attempt", async () => {
  submit = async () => problem(401);
  mount();
  await fill();
  send();
  await screen.findByText(/We could not confirm the result/);
  send();
  expect(posts()).toHaveLength(1);
  expect(screen.getByLabelText("Password", { exact: true })).toHaveValue("password123");
  fireEvent.click(screen.getByRole("button", { name: "Reload invitation" }));
  await screen.findByLabelText("Email");
  expect(screen.getByRole("button", { name: "Create account" })).not.toBeDisabled();
  expect(fetchMock.mock.calls.some(([url]) => String(url).includes("/auth/refresh"))).toBe(false);
});
it.each(["account", "route"])(
  "rejects delayed installation after a %s change and blocks double submit",
  async (change) => {
    let resolve!: (response: Response) => void;
    submit = () =>
      new Promise((done) => {
        resolve = done;
      });
    mount();
    await fill();
    const form = screen.getByRole("button", { name: "Create account" }).closest("form")!;
    fireEvent.submit(form);
    fireEvent.submit(form);
    await waitFor(() => expect(posts()).toHaveLength(1));
    if (change === "account") {
      setAccessToken("other-account");
      setAccessToken(null);
    } else fireEvent.click(screen.getByRole("button", { name: "Leave invitation" }));
    await act(async () => {
      resolve(json(accepted, 201));
    });
    expect(auth.completeLogin).not.toHaveBeenCalled();
    expect(screen.queryByText("Household setup")).toBeNull();
  },
);

it("joins a link invitation through the Silo app without creating anything first", async () => {
  lookup = async () => json({ ...linkInvitation, app_join: true });
  const { container } = mount();
  fireEvent.click(await screen.findByRole("button", { name: "Join with the Silo app" }));
  fireEvent.change(screen.getByLabelText("Username"), { target: { value: " sam " } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  await screen.findByText("sam");
  expectNoLinkCarrying(container, issuedCode.code);
  expect(screen.getByRole("img", { name: "Scan code for the Silo app" })).toBeVisible();
  fireEvent.click(screen.getByText("Enter the code manually"));
  expect(screen.getByText(issuedCode.code)).toBeVisible();
  expectNoLinkCarrying(container, issuedCode.code);
  expect(bodiesSentTo(fetchMock, "/api/v2/invitations/app-code")).toEqual([
    { token: "first-secret", username: "sam" },
  ]);
  expect(posts()).toHaveLength(0);
  expect(auth.completeLogin).not.toHaveBeenCalled();
});
