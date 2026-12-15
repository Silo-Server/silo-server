// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { V2ProblemError } from "@/api/v2/request";
import { expectNoLinkCarrying } from "./codeLinkGuard.test-support";
import { OpenInSiloSection } from "./OpenInSiloSection";

const state = vi.hoisted(() => ({
  user: { id: 7, username: "sam" },
  capability: {} as Record<string, unknown>,
  access: {} as Record<string, unknown>,
  createSessionAppCode: vi.fn(),
  selectProfile: vi.fn(),
  verifyProfilePin: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({
    user: state.user,
    isImpersonating: false,
    profile: { id: "p-main", name: "Main", has_pin: true },
    selectProfile: state.selectProfile,
    verifyProfilePin: state.verifyProfilePin,
    logoutOfSiloOnly: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/appKeySession", () => ({
  useAppKeyCapability: () => state.capability,
  useAppKeySessionAccess: () => state.access,
}));
vi.mock("@/api/v2/appCodes", () => ({ createSessionAppCode: state.createSessionAppCode }));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const code = {
  code: "2t5oNw5THx0tyCc3SnhX0kz2PYJup7MIdr0Mmx9ps0o",
  expires_in: 600,
  server_address: "https://media.example.com",
  link_allowed: false,
};

function problem(type: string, status: number) {
  return new V2ProblemError("createAppCode", {
    type: `https://siloserver.org/docs/api/v2/problems/${type}`,
    title: type,
    status,
    detail: type,
    instance: "urn:silo:request:test",
  });
}

function mount() {
  render(
    <MemoryRouter>
      <OpenInSiloSection />
    </MemoryRouter>,
  );
}

beforeEach(() => {
  state.createSessionAppCode.mockReset();
  state.user = { id: 7, username: "sam" };
  state.capability = { data: { state: "available", app_codes: true }, refetch: vi.fn() };
  state.access = {
    isPending: false,
    data: { list: true, manage: true, approve: false, sign_in_again: false },
    refetch: vi.fn(),
  };
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

// A failed read of what this session may do must not look like a server
// without the Silo app: the section says so and offers to ask again.
it("offers a retry when the session answer can't be read", () => {
  state.access = { isPending: false, isError: true, data: undefined, refetch: vi.fn() };
  mount();
  expect(screen.getByRole("heading", { name: "Silo app" })).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  expect(state.access.refetch).toHaveBeenCalledTimes(1);
});

// A main profile whose PIN this browser hasn't proven is asked for it, and
// the code is requested again with the verified profile.
it("asks for the main profile's PIN and tries again", async () => {
  state.createSessionAppCode
    .mockRejectedValueOnce(problem("profile_verification_required", 403))
    .mockResolvedValueOnce(code);
  state.verifyProfilePin.mockResolvedValue({ valid: true, profile_token: "tok" });
  mount();
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  const pin = await screen.findByLabelText("PIN");
  fireEvent.change(pin, { target: { value: "1234" } });
  fireEvent.submit(pin.closest("form")!);
  await screen.findByText(code.code);
  expect(state.selectProfile).toHaveBeenCalledWith(
    expect.objectContaining({ id: "p-main" }),
    "tok",
  );
  await waitFor(() => expect(state.createSessionAppCode).toHaveBeenCalledTimes(2));
});

// The request isn't acting as the household's main profile: say so, rather
// than the generic failure.
it("says only the main profile can open Silo", async () => {
  state.createSessionAppCode.mockRejectedValueOnce(problem("main_profile_required", 403));
  mount();
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Only the household’s main profile can get a code",
  );
});

// The server refused this session though the access answer said it may:
// the person gets the notice for this session instead of a silent button.
it("shows the session notice when the server refuses this sign-in", async () => {
  state.createSessionAppCode.mockRejectedValueOnce(problem("permission_denied", 403));
  mount();
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  expect(await screen.findByText("Manage your devices in the Silo app.")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Get a code for the Silo app" })).toBeNull();
  expect(state.access.refetch).toHaveBeenCalledTimes(1);
});

// A session code reaches an existing account, so it is shown to type and is
// never put in anything a device could open: no href, no src, no QR code
// but the scan code, and no text with a URL that carries the code. Any app can claim a link's scheme and
// would redeem the code first.
it("never puts the session code in a link", async () => {
  state.createSessionAppCode.mockResolvedValueOnce(code);
  const { container } = render(
    <MemoryRouter>
      <OpenInSiloSection />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  expect(await screen.findByText(code.code)).toBeTruthy();
  expect(screen.getAllByRole("definition")[0]?.textContent).toBe(code.server_address);
  expect(screen.getByRole("img", { name: "Scan code for the Silo app" })).toBeTruthy();
  expectNoLinkCarrying(container, code.code);
  expect(container.querySelector("a, img, canvas")).toBeNull();
});

it("directs a surviving password session to the provider when local login is disabled", async () => {
  state.createSessionAppCode.mockRejectedValueOnce(problem("local_login_disabled", 403));
  mount();
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(/sign in with your provider/i);
});

it.each([
  { data: { state: "available", app_codes: false } },
  { data: { state: "available" } },
  { data: { state: "disabled", app_codes: true } },
  { isError: true, data: { state: "available", app_codes: true } },
])("keeps setup out of Account without a confirmed app-code capability (%o)", (capability) => {
  state.capability = capability;
  const view = render(<OpenInSiloSection showDevicesLink />, { wrapper: MemoryRouter });
  expect(view.container).toBeEmptyDOMElement();
});

it("forgets a displayed code when enrollment closes and reopens", async () => {
  state.createSessionAppCode.mockResolvedValueOnce(code);
  const view = render(<OpenInSiloSection />);
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  await screen.findByText(code.code);
  state.capability = { data: { state: "available", app_codes: false } };
  view.rerender(<OpenInSiloSection />);
  expect(view.container).toBeEmptyDOMElement();
  state.capability = { data: { state: "available", app_codes: true } };
  view.rerender(<OpenInSiloSection />);
  expect(screen.queryByText(code.code)).toBeNull();
  expect(screen.getByRole("button", { name: "Get a code for the Silo app" })).toBeEnabled();
});

it("keeps the original expiry while the session access check recovers", async () => {
  state.createSessionAppCode.mockResolvedValueOnce(code);
  const view = render(<OpenInSiloSection />);
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  await screen.findByText(code.code);
  const access = state.access;
  state.access = { ...access, isError: true };
  view.rerender(<OpenInSiloSection />);
  expect(screen.queryByText(code.code)).toBeNull();
  const clock = vi.spyOn(Date, "now").mockReturnValue(Date.now() + code.expires_in * 1000);
  try {
    state.access = access;
    view.rerender(<OpenInSiloSection />);
    expect(screen.queryByText(code.code)).toBeNull();
    expect(screen.getByText("This code has expired.")).toBeVisible();
  } finally {
    clock.mockRestore();
  }
});

it("stops offering codes if the server disables setup after the capability read", async () => {
  state.createSessionAppCode.mockRejectedValueOnce(problem("capability_disabled", 409));
  let finish!: () => void;
  const checking = new Promise<void>((resolve) => (finish = resolve));
  state.capability.refetch = vi.fn(() => checking);
  const view = render(<OpenInSiloSection />);
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  await waitFor(() => expect(state.capability.refetch).toHaveBeenCalledOnce());
  expect(view.container).toBeEmptyDOMElement();
  state.capability = { data: { state: "available", app_codes: false } };
  view.rerender(<OpenInSiloSection />);
  await act(async () => finish());
  expect(view.container).toBeEmptyDOMElement();
});

it("offers a fresh attempt when setup is available after a refusal", async () => {
  state.createSessionAppCode
    .mockRejectedValueOnce(problem("capability_disabled", 409))
    .mockResolvedValueOnce(code);
  const refetch = vi.fn().mockResolvedValue({ data: state.capability.data });
  state.capability.refetch = refetch;
  mount();
  const action = { name: "Get a code for the Silo app" };
  fireEvent.click(screen.getByRole("button", action));
  await waitFor(() => expect(refetch).toHaveBeenCalledOnce());
  expect(state.createSessionAppCode).toHaveBeenCalledOnce();
  fireEvent.click(await screen.findByRole("button", action));
  expect(await screen.findByText(code.code)).toBeTruthy();
  expect(state.createSessionAppCode).toHaveBeenCalledTimes(2);
});

it("ignores an in-flight PIN result when setup closes", async () => {
  let finish!: (response: { valid: boolean; profile_token: string }) => void;
  const pinResult = new Promise<{ valid: boolean; profile_token: string }>((resolve) => {
    finish = resolve;
  });
  state.createSessionAppCode.mockRejectedValueOnce(problem("profile_verification_required", 403));
  state.verifyProfilePin.mockReturnValueOnce(pinResult);
  const view = render(<OpenInSiloSection />);
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  const pin = await screen.findByLabelText("PIN");
  fireEvent.change(pin, { target: { value: "1234" } });
  fireEvent.submit(pin.closest("form")!);
  state.capability = { data: { state: "available", app_codes: false } };
  view.rerender(<OpenInSiloSection />);
  await act(async () => finish({ valid: true, profile_token: "token" }));
  expect(state.selectProfile).not.toHaveBeenCalled();
  expect(state.createSessionAppCode).toHaveBeenCalledOnce();
});

it("discards a code when the account changes on the settings page", async () => {
  state.createSessionAppCode.mockResolvedValueOnce(code);
  const view = render(<OpenInSiloSection />);
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  await screen.findByText(code.code);
  state.user = { id: 8, username: "lee" };
  view.rerender(<OpenInSiloSection />);
  expect(screen.queryByText(code.code)).toBeNull();
  expect(screen.getByText("lee")).toBeVisible();
  expect(state.createSessionAppCode).toHaveBeenCalledOnce();
});

it("links to the device list from Account without issuing a code", () => {
  render(
    <MemoryRouter>
      <OpenInSiloSection showDevicesLink />
    </MemoryRouter>,
  );
  expect(screen.getByRole("link", { name: "Silo app devices" })).toHaveAttribute(
    "href",
    "/settings/sessions#devices",
  );
  expect(state.createSessionAppCode).not.toHaveBeenCalled();
});
