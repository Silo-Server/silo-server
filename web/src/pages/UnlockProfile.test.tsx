// @vitest-environment jsdom
import { act, cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setRefreshToken } from "@/api/client";
import { bodiesSentTo, json, openLink, renderRoutes } from "./authPage.test-support";
import UnlockProfile from "./UnlockProfile";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: null, profile: null }) }));
vi.mock("@/hooks/useBranding", () => ({ useBranding: () => ({ serverName: "Branded" }) }));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));

const CODE = "k3-Zq_code";
const summary = {
  status: "pending",
  profile_name: "Laura",
  device_name: "Living room TV",
  device_platform: "tvos",
  server_name: "Media Room",
  server_id: "3f2a9d5e",
  expires_at: "2026-01-02T03:14:05.678Z",
};
const ENDED = /This code no longer works/;
const OFFLINE = /Couldn’t get an answer from the server/;

const fetchMock = vi.fn<typeof fetch>();
let lookup: () => Promise<Response>;
let verify: () => Promise<Response>;

function refusal(status: number, type: string, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify({ type, title: type, status }), {
    status,
    headers: { "Content-Type": "application/problem+json", ...headers },
  });
}
function mount(link = `/unlock#${CODE}`) {
  openLink(link);
  return renderRoutes("/unlock", { "/unlock": <UnlockProfile /> });
}
const lookups = () => bodiesSentTo(fetchMock, "/api/v2/pin-requests/lookup");
const checks = () => bodiesSentTo(fetchMock, "/api/v2/pin-requests/verify");
const pinField = () => screen.findByLabelText<HTMLInputElement>("PIN");
const unlockButton = () => screen.getByRole<HTMLButtonElement>("button", { name: "Unlock" });
async function enter(pin: string) {
  fireEvent.change(await pinField(), { target: { value: pin } });
  fireEvent.click(unlockButton());
}

beforeEach(() => {
  setAccessToken(null);
  setRefreshToken(null);
  lookup = async () => json(summary);
  verify = async () => json({ valid: true, status: "approved" });
  fetchMock.mockImplementation((url) => (String(url).endsWith("/lookup") ? lookup() : verify()));
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.clearAllMocks();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("unlocks the TV with the PIN and keeps the code out of every URL", async () => {
  mount();
  fireEvent.change(await pinField(), { target: { value: "123456" } });
  expect(screen.getByText("Unlock Laura")).toBeTruthy();
  expect(screen.getByText(/Living room TV/)).toBeTruthy();
  expect(screen.getByText("Media Room")).toBeTruthy();
  expect(screen.getByText("Continue only if you chose this on the TV.")).toBeTruthy();
  // jsdom serves the page over plain HTTP.
  expect(screen.getByText(/isn’t encrypted/)).toBeTruthy();
  expect(checks()).toEqual([]);

  fireEvent.click(unlockButton());
  const done = await screen.findByText("Done. You can put your phone away.");
  await waitFor(() => expect(document.activeElement).toBe(done));
  expect(lookups()).toEqual([{ code: CODE }]);
  expect(checks()).toEqual([{ code: CODE, pin: "123456" }]);
  expect(window.location.href).not.toContain(CODE);
  expect(fetchMock.mock.calls.some(([url]) => String(url).includes(CODE))).toBe(false);
});

it("sends one check for a double tap", async () => {
  let answer = (_: Response) => {};
  verify = () => new Promise((resolve) => (answer = resolve));
  mount();
  fireEvent.change(await pinField(), { target: { value: "1234" } });
  const form = unlockButton().closest("form")!;
  act(() => {
    form.requestSubmit();
    form.requestSubmit();
  });
  fireEvent.submit(form);
  expect(checks()).toHaveLength(1);
  answer(json({ valid: true, status: "approved" }));
  await screen.findByText(/^Done\./);
  expect(checks()).toHaveLength(1);
});

it("clears and focuses the field after a wrong PIN, and drops the error on typing", async () => {
  verify = async () => json({ valid: false, status: "pending" });
  mount();
  await enter("1111");
  expect((await screen.findByRole("alert")).textContent).toBe("Incorrect PIN");
  const field = await pinField();
  expect(field.value).toBe("");
  await waitFor(() => expect(document.activeElement).toBe(field));
  fireEvent.change(field, { target: { value: "2" } });
  expect(screen.queryByRole("alert")).toBeNull();
});

it("ends the form when the fifth wrong PIN fails the request", async () => {
  verify = async () => json({ valid: false, status: "failed" });
  mount();
  await enter("1111");
  await screen.findByText(/Wait five minutes, then scan the new code/);
  expect(screen.queryByLabelText("PIN")).toBeNull();
});

/** Submits a PIN the server refuses for 90 seconds, on fake timers. */
async function getLimited() {
  verify = async () => refusal(429, "rate_limited", { "Retry-After": "90" });
  const page = mount();
  await pinField();
  vi.useFakeTimers();
  fireEvent.change(screen.getByLabelText("PIN"), { target: { value: "1111" } });
  fireEvent.click(unlockButton());
  await act(() => vi.advanceTimersByTimeAsync(0));
  return page;
}

/** Passes the 90 seconds; each act lets the page set its next timer. */
async function waitOut() {
  await act(() => vi.advanceTimersByTimeAsync(31_000));
  await act(() => vi.advanceTimersByTimeAsync(60_000));
}

it("holds Unlock back while tries are limited, then looks the code up again", async () => {
  await getLimited();
  // The limit can come from other people's tries, so no PIN is called wrong.
  expect(screen.getByRole("alert").textContent).toBe("Too many tries. Try again in 2 minutes.");
  fireEvent.change(screen.getByLabelText("PIN"), { target: { value: "1234" } });
  expect(unlockButton().disabled).toBe(true);
  fireEvent.submit(unlockButton().closest("form")!);
  expect(checks()).toHaveLength(1);
  await act(() => vi.advanceTimersByTimeAsync(31_000));
  expect(screen.getByRole("alert").textContent).toBe("Too many tries. Try again in 1 minute.");
  expect(lookups()).toHaveLength(1);

  let answer = (_: Response) => {};
  lookup = () => new Promise((resolve) => (answer = resolve));
  await act(() => vi.advanceTimersByTimeAsync(60_000));
  expect(lookups()).toEqual([{ code: CODE }, { code: CODE }]);
  expect(screen.queryByLabelText("PIN")).toBeNull();
  await act(async () => answer(json(summary)));
  expect(screen.queryByRole("alert")).toBeNull();
  fireEvent.change(screen.getByLabelText("PIN"), { target: { value: "1234" } });
  expect(unlockButton().disabled).toBe(false);
});

it("lets the PIN be tried again when the server gives no wait", async () => {
  verify = async () => refusal(429, "rate_limited");
  mount();
  await enter("1111");
  expect((await screen.findByRole("alert")).textContent).toBe("Too many tries. Try again later.");
  fireEvent.change(await pinField(), { target: { value: "1234" } });
  expect(unlockButton().disabled).toBe(false);
});

it.each([
  ["the ended state", async () => refusal(404, "not_found"), ENDED],
  ["a retry", () => Promise.reject(new TypeError("Failed to fetch")), OFFLINE],
])("shows %s when the lookup after the wait finds no request", async (_name, answer, message) => {
  await getLimited();
  lookup = answer;
  await waitOut();
  expect(screen.getByText(message)).toBeTruthy();
  expect(screen.queryByLabelText("PIN")).toBeNull();
  expect(screen.queryByRole("button", { name: "Try again" }) !== null).toBe(message === OFFLINE);
});

it("cancels the wait, or the lookup after it, when the page is left", async () => {
  const waiting = await getLimited();
  waiting.unmount();
  await waitOut();
  expect(lookups()).toHaveLength(1);
  vi.useRealTimers();

  const lookingUp = await getLimited();
  lookup = () => new Promise(() => {});
  await waitOut();
  expect(lookups()).toHaveLength(3);
  const signal = fetchMock.mock.lastCall?.[1]?.signal;
  expect(signal?.aborted).toBe(false);
  lookingUp.unmount();
  expect(signal?.aborted).toBe(true);
});

it("calls a PIN the server finds too long incorrect", async () => {
  verify = async () => refusal(422, "validation_failed");
  mount();
  await enter("1".repeat(73));
  expect((await screen.findByRole("alert")).textContent).toBe("Incorrect PIN");
});

it.each([
  ["at the lookup", () => (lookup = async () => refusal(404, "not_found"))],
  ["at the check", () => (verify = async () => refusal(404, "not_found"))],
])("asks for the new code when the code ended %s", async (where, arrange) => {
  arrange();
  mount();
  if (where === "at the check") await enter("1234");
  const message = await screen.findByText(ENDED);
  await waitFor(() => expect(document.activeElement).toBe(message));
  expect(screen.queryByLabelText("PIN")).toBeNull();
});

it("keeps the PIN when a check gets no answer, so Unlock works again", async () => {
  verify = async () => {
    throw new TypeError("Failed to fetch");
  };
  mount();
  await enter("1234");
  expect((await screen.findByRole("alert")).textContent).toMatch(OFFLINE);
  expect((await pinField()).value).toBe("1234");
  verify = async () => json({ valid: true, status: "approved" });
  fireEvent.click(unlockButton());
  await screen.findByText(/^Done\./);
  expect(checks()).toHaveLength(2);
});

it("looks the code up again after a failed load", async () => {
  lookup = async () => refusal(500, "internal_error");
  mount();
  await screen.findByText(OFFLINE);
  lookup = async () => json(summary);
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  const field = await pinField();
  await waitFor(() => expect(document.activeElement).toBe(field));
});

it("asks for a scan when opened without a code, and sends nothing", async () => {
  mount("/unlock");
  await screen.findByText(/Scan the QR code/);
  expect(fetchMock).not.toHaveBeenCalled();
});

it("offers the app link on phones and tablets only", async () => {
  mount();
  await pinField();
  expect(screen.queryByRole("link", { name: "Open in the Silo app" })).toBeNull();
  cleanup();
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Mozilla/5.0 (Linux; Android 16)");
  mount();
  const link = await screen.findByRole("link", { name: "Open in the Silo app" });
  expect(link.getAttribute("href")).toBe(
    `silo://pin?server=3f2a9d5e&url=${encodeURIComponent(window.location.origin)}&code=${CODE}`,
  );
  cleanup();
  // Safari on an iPad reports a Mac; only its touch screen tells them apart.
  vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Mozilla/5.0 (Macintosh)");
  vi.stubGlobal("navigator", Object.create(navigator, { maxTouchPoints: { value: 5 } }));
  mount();
  await screen.findByRole("link", { name: "Open in the Silo app" });
});
