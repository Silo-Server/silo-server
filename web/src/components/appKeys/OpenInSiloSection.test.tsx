// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  getProfileToken,
  onProfileUnverified,
  setAccessToken,
  setProfileId,
  setProfileToken,
} from "@/api/client";
import profileVerificationRequired from "../../../../contracts/api/v2/fixtures/profile_verification_required.json";
import { refusal } from "@/test/secondFactorProblem";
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
  onProfileUnverified(null);
  setProfileId(null);
  setProfileToken(null);
  setAccessToken(null);
  vi.unstubAllGlobals();
  vi.clearAllMocks();
});

// Exercise the real request boundary. The default auth listener drops the
// profile, which would unmount the local PIN prompt before it could render.
async function requestWithRejectedProof(proof: string | null = "expired") {
  const api = await vi.importActual<typeof import("@/api/v2/appCodes")>("@/api/v2/appCodes");
  state.createSessionAppCode.mockImplementation(api.createSessionAppCode);
  setAccessToken("fixture-account");
  setProfileId("p-main");
  setProfileToken(proof);
  const clear = vi.fn(() => setProfileId(null));
  onProfileUnverified(clear);
  const send = vi
    .fn<typeof fetch>()
    .mockResolvedValueOnce(
      Response.json(profileVerificationRequired, {
        status: 403,
        headers: { "Content-Type": "application/problem+json" },
      }),
    )
    .mockResolvedValueOnce(Response.json(code));
  vi.stubGlobal("fetch", send);
  const view = render(<OpenInSiloSection />);
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  const pin = await screen.findByLabelText("PIN");
  expect(getProfileToken()).toBeNull();
  expect(clear).not.toHaveBeenCalled();
  return { ...view, pin, send, clear };
}

it.each([null, "expired"])(
  "verifies before retrying a rejected main profile (%s)",
  async (initial) => {
    const { pin, send, clear } = await requestWithRejectedProof(initial);
    state.verifyProfilePin.mockResolvedValueOnce({ valid: true, profile_token: "renewed" });
    state.selectProfile.mockImplementationOnce((profile, proof) => {
      setProfileId(profile.id);
      setProfileToken(proof);
    });
    fireEvent.change(pin, { target: { value: "1234" } });
    fireEvent.submit(pin.closest("form")!);
    await screen.findByText(code.code);
    expect(send).toHaveBeenCalledTimes(2);
    const headers = new Headers(send.mock.calls[1]?.[1]?.headers);
    expect(headers.get("X-Profile-Id")).toBe("p-main");
    expect(headers.get("X-Profile-Token")).toBe("renewed");
    expect(clear).not.toHaveBeenCalled();
  },
);

it("clears an unverified profile when the person cancels the PIN prompt", async () => {
  const { pin, clear, send } = await requestWithRejectedProof();
  fireEvent.keyDown(pin, { key: "Escape" });
  await waitFor(() => expect(clear).toHaveBeenCalledOnce());
  expect(send).toHaveBeenCalledOnce();
});

// A session code reaches an existing account, so it is shown to type and is
// never put in anything a device could open: no href, no src, no QR code
// but the scan code, and no text with a URL that carries the code. Any app can claim a link's scheme and
// would redeem the code first.
it("says nothing went wrong when the person closed the code dialog", async () => {
  const closed = refusal(403, "recent_second_factor_required");
  closed.message = "Nothing was changed, because no code was entered.";
  state.createSessionAppCode.mockRejectedValue(closed);
  render(
    <MemoryRouter>
      <OpenInSiloSection />
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Get a code for the Silo app" }));
  expect(await screen.findByText(closed.message)).toBeInTheDocument();
  expect(screen.queryByRole("alert")).toBeNull();
});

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
