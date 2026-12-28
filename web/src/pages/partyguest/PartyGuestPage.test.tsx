import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import App from "@/App";
import { setAccessToken } from "@/api/client";
import { moveLinkTokenOutOfAddress } from "@/lib/linkToken";
import { addLeaving, loadSeat } from "@/lib/partyGuestSeat";
import { fixturePlanV3, fixtureSubtitleInventoryItemV3 } from "@/player/protocol-v3.fixtures";
import { storage } from "@/utils/storage";

vi.mock("@/lib/routeChunkPrefetch", () => ({
  prefetchRouteChunks: () => () => {},
  scheduleWhenIdle: () => () => {},
}));

const GUEST_API = "/api/v2/watch-party-guest";
const INVITE = `wpi_${"A".repeat(43)}`;
const PASS = `wpg_${"B".repeat(43)}`;

interface Sent {
  operation: string;
  url: string;
  headers: Headers;
  body: Record<string, unknown> | null;
}

let sent: Sent[];
let sockets: FakeSocket[];
let answers: Record<string, () => Response | Promise<Response>>;
let room: Record<string, unknown>;

class FakeSocket extends EventTarget {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;
  readyState = 0;
  readonly protocol: string;
  constructor(
    readonly url: string,
    protocols: string[] = [],
  ) {
    super();
    this.protocol = protocols[0] ?? "";
    sockets.push(this);
    queueMicrotask(() => {
      this.readyState = 1;
      this.dispatchEvent(new Event("open"));
    });
  }
  send() {}
  close() {
    if (this.readyState === 3) return;
    this.readyState = 3;
    this.dispatchEvent(new CloseEvent("close"));
  }
  receive(frame: object) {
    this.dispatchEvent(new MessageEvent("message", { data: JSON.stringify(frame) }));
  }
}

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
const problem = (status: number, type: string, more: object = {}) =>
  json({ type: `https://siloserver.org/problems/${type}`, title: type, status, ...more }, status);

function decision() {
  const plan = fixturePlanV3({
    delivery: "original_http",
    stream: {
      url: "/stream/session-1?st=signed",
      protocol: "http_progressive",
      headers: {},
      header_refresh: "none",
    },
    subtitle: { mode: "off", inventory: [fixtureSubtitleInventoryItemV3()] },
  });
  return {
    protocol_version: 3,
    server_features: ["playback_plan_v3"],
    outcome: "playable",
    session_id: "session-1",
    playback_plan: {
      ...plan,
      requested_media_file_id: "7",
      effective_media_file_id: "7",
      source: { ...plan.source, media_file_id: "7", container: "mp4" },
    },
  };
}

function guestSession() {
  return {
    guest: { id: "g1", display_name: "Alex" },
    room,
    title: {
      selection_revision: room.selection_revision,
      type: "movie",
      title: "Harbour Lights",
      year: 2024,
      duration_seconds: 3600,
      audio_tracks: [
        { index: 0, language: "en", label: "English", codec: "aac", channels: 2 },
        { index: 1, language: "de", label: "German", codec: "aac", channels: 2 },
      ],
    },
  };
}

async function answer(input: RequestInfo | URL, init?: RequestInit): Promise<Response> {
  const url = new URL(String(input instanceof Request ? input.url : input), window.location.origin);
  const operation = `${init?.method ?? "GET"} ${url.pathname.replace(GUEST_API, "")}`;
  sent.push({
    operation,
    url: url.href,
    headers: new Headers(init?.headers),
    body: typeof init?.body === "string" ? JSON.parse(init.body) : null,
  });
  const override = answers[operation];
  if (override) return override();
  switch (operation) {
    case "POST /lookup":
      return json({ host_name: "Sam", server_name: "Silo", expires_at: "2030-01-01T00:00:00Z" });
    case "POST /claim":
      return json({ guest: { id: "g1", display_name: "Alex" }, room_id: "r1" });
    case "GET /session":
      return json(guestSession());
    case "POST /ws-ticket":
      return json({ ticket: "ticket", expires_at: "2030-01-01T00:00:00Z" });
    case "GET /playback/capabilities":
      return json({
        state: "available",
        allowed: true,
        protocol_versions: [3],
        features: ["playback_plan_v3", "fixed_media_file_v1"],
        installation_id: "installation",
      });
    case "POST /playback/start":
      return json(decision());
    case "DELETE /session":
      return new Response(null, { status: 204 });
    default:
      return json({});
  }
}

/** This browser is already a guest in a party. */
const holdSeat = () =>
  localStorage.setItem(
    "silo.partyGuest",
    JSON.stringify({ pass: PASS, guestId: "g1", name: "Alex" }),
  );
const passes = (operation: string) =>
  sent
    .filter((entry) => entry.operation === operation)
    .map((entry) => entry.headers.get("Authorization")?.replace("Bearer ", ""));
const ended = () => problem(410, "watch_party_guest_ended", { reason: "room_ended" });
const down = () => problem(503, "service_unavailable");
const usedLink = () => problem(404, "watch_party_invite_invalid");

const count = (operation: string) => sent.filter((entry) => entry.operation === operation).length;

/** Changes the room and tells the guest, as the server does. */
async function roomBecomes(change: Record<string, unknown>) {
  room = { ...room, ...change, generation: Number(room.generation) + 1 };
  await act(async () => sockets.at(-1)!.receive({ type: "snapshot", room }));
}

function open(link: string) {
  window.history.replaceState(null, "", link);
  moveLinkTokenOutOfAddress();
  // The router reads the address when the app's module loads; tell it again.
  act(() => {
    window.dispatchEvent(new PopStateEvent("popstate", { state: window.history.state }));
  });
  render(<App />);
}

async function join(name = "Alex") {
  const field = await screen.findByLabelText("Your name", {}, { timeout: 5000 });
  fireEvent.change(field, { target: { value: name } });
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
}

beforeEach(() => {
  localStorage.clear();
  sent = [];
  sockets = [];
  answers = {};
  room = {
    room_id: "r1",
    phase: "lobby",
    playback_state: "paused",
    selection_revision: 1,
    is_paused: true,
    anchor_position_seconds: 0,
    anchor_updated_at: "2026-01-01T00:00:00Z",
    generation: 1,
    host_name: "Sam",
    host_connected: true,
    can_start: false,
    self_ignore_wait: false,
    members: [
      { display_name: "Sam", is_host: true, is_self: false, is_guest: false },
      { display_name: "Alex", is_host: false, is_self: true, is_guest: true },
    ],
  };
  // Somebody is signed in in this browser.
  storage.set(storage.KEYS.REFRESH_TOKEN, "account-refresh");
  storage.set(storage.KEYS.PROFILE_ID, "account-profile");
  setAccessToken("account-access");
  vi.stubGlobal("fetch", vi.fn(answer));
  vi.stubGlobal("WebSocket", FakeSocket);
  vi.stubGlobal("matchMedia", (media: string) => ({
    matches: false,
    media,
    addEventListener: () => {},
    removeEventListener: () => {},
  }));
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue();
  vi.spyOn(HTMLMediaElement.prototype, "pause").mockReturnValue();
  vi.spyOn(HTMLMediaElement.prototype, "load").mockReturnValue();
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("probably");
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  setAccessToken(null);
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it("sends nothing of the signed-in account, and keeps the pass out of every address", async () => {
  const addresses: string[] = [];
  const setAttribute = Element.prototype.setAttribute;
  vi.spyOn(Element.prototype, "setAttribute").mockImplementation(function (
    this: Element,
    name,
    value,
  ) {
    if (name === "src" || name === "href") addresses.push(value);
    setAttribute.call(this, name, value);
  });

  open(`/party-guest#${INVITE}`);
  await screen.findByText("Join Sam’s Watch Party", {}, { timeout: 15_000 });
  expect(window.location.href).not.toContain("wpi_");
  expect(count("POST /claim")).toBe(0);

  await join();
  await screen.findByText("Waiting for Sam to start");
  await roomBecomes({ phase: "playing", playback_state: "playing", can_start: true });
  await waitFor(() => expect(document.querySelector("video")).not.toBeNull());
  await waitFor(() => expect(count("POST /playback/route-events")).toBeGreaterThan(0));

  const start = sent.find((entry) => entry.operation === "POST /playback/start")!;
  expect(start.body).toMatchObject({ selection_revision: 1 });
  expect(start.body).not.toHaveProperty("file_id");
  expect(start.body).not.toHaveProperty("profile_id");

  const pass = loadSeat()!.pass;
  for (const { url, headers, operation } of sent) {
    const { pathname } = new URL(url);
    expect(pathname, operation).toMatch(/^\/api\/v2\/(watch-party-guest|stream)\//);
    expect(JSON.stringify([...headers]), operation).not.toMatch(/account-|x-profile/i);
  }
  expect(sent.filter((entry) => entry.url.includes(GUEST_API)).length).toBeGreaterThan(4);
  const everywhere = [
    ...sent.map((entry) => entry.url),
    ...sockets.map((socket) => socket.url),
    ...addresses,
    document.querySelector("video")!.src,
    document.title,
    window.location.href,
  ].join("\n");
  expect(everywhere).not.toContain(pass);
  expect(everywhere).not.toContain("account-");
  expect(sockets.every((socket) => new URL(socket.url).pathname === `${GUEST_API}/ws`)).toBe(true);
  // The first test in the file also loads the page and the player.
}, 20_000);

it("says when the party is full and joins once there is room", async () => {
  answers["POST /claim"] = () => problem(409, "watch_party_guest_limit");
  open(`/party-guest#${INVITE}`);
  await join();
  expect(await screen.findByRole("alert")).toHaveTextContent("This party is full");
  delete answers["POST /claim"];
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await screen.findByText("Waiting for Sam to start");
  const claims = sent.filter((entry) => entry.operation === "POST /claim");
  expect(claims.map((entry) => entry.body?.guest_pass)).toEqual([
    claims[0]!.body?.guest_pass,
    claims[0]!.body?.guest_pass,
  ]);
});

it("tells a guest before and after leaving that their link may still work", async () => {
  holdSeat();
  open("/party-guest");
  fireEvent.click(await screen.findByRole("button", { name: "Leave party" }, { timeout: 5000 }));
  const question = await screen.findByRole("alertdialog");
  expect(question).toHaveTextContent("open your link again");
  fireEvent.click(within(question).getByRole("button", { name: "Leave party" }));
  await screen.findByText("You've left the party");
  expect(screen.getByText(/open your link again/)).toBeInTheDocument();
  expect(loadSeat()).toBeNull();
});

it("gives up a place the server could not be told about, once it can", async () => {
  holdSeat();
  answers["DELETE /session"] = () => Promise.reject(new TypeError("Failed to fetch"));
  open("/party-guest");
  fireEvent.click(await screen.findByRole("button", { name: "Leave party" }, { timeout: 5000 }));
  const question = await screen.findByRole("alertdialog");
  fireEvent.click(within(question).getByRole("button", { name: "Leave party" }));
  await screen.findByText("You've left the party");
  expect(loadSeat()).toBeNull();
  await waitFor(() => expect(count("DELETE /session")).toBe(1));

  // The link was for one person, so opening it again cannot free the place.
  cleanup();
  answers["POST /lookup"] = usedLink;
  answers["DELETE /session"] = () => new Response("no such site", { status: 404 });
  open(`/party-guest#${INVITE}`);
  await screen.findByText("This link doesn't work");
  await waitFor(() => expect(count("DELETE /session")).toBe(2));

  delete answers["DELETE /session"];
  await act(async () => window.dispatchEvent(new Event("online")));
  await waitFor(() => expect(count("DELETE /session")).toBe(3));
  expect(passes("DELETE /session")).toEqual([PASS, PASS, PASS]);

  // It is done: nothing is sent again.
  await waitFor(() => expect(JSON.stringify({ ...localStorage })).not.toContain(PASS));
  await act(async () => window.dispatchEvent(new Event("online")));
  expect(count("DELETE /session")).toBe(3);
});

it("gives up a place that another tab left behind", async () => {
  open(`/party-guest#${INVITE}`);
  await screen.findByLabelText("Your name", {}, { timeout: 5000 });
  addLeaving(PASS);
  await act(async () => window.dispatchEvent(new StorageEvent("storage")));
  await waitFor(() => expect(passes("DELETE /session")).toEqual([PASS]));
});

it.each([
  ["confirms it", () => new Response(null, { status: 204 })],
  ["says the place is gone", ended],
  ["does not know it any more", () => problem(401, "invalid_token")],
])("keeps the new place while giving up the old one until the server %s", async (_, answered) => {
  holdSeat();
  // A proxy asking for its own sign-in says nothing about the place.
  answers["DELETE /session"] = () => problem(401, "about:blank");
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Leave your current party?");
  vi.useFakeTimers({ shouldAdvanceTime: true });
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await waitFor(() => expect(count("DELETE /session")).toBe(1));
  const seat = loadSeat()!;
  expect(seat.pass).not.toBe(PASS);

  // The browser was never offline, so only time brings the next try.
  answers["DELETE /session"] = answered;
  await act(() => vi.advanceTimersByTimeAsync(6_000));
  await waitFor(() => expect(count("DELETE /session")).toBe(2));
  await waitFor(() => expect(JSON.stringify({ ...localStorage })).not.toContain(PASS));
  await act(async () => window.dispatchEvent(new Event("online")));
  expect(passes("DELETE /session")).toEqual([PASS, PASS]);
  expect(loadSeat()).toEqual(seat);
  expect(screen.getByText("Waiting for Sam to start")).toBeInTheDocument();
});

it("offers tracks but no way to control playback", async () => {
  holdSeat();
  room = { ...room, phase: "playing", playback_state: "playing", can_start: true };
  open("/party-guest");
  await screen.findByRole("button", { name: /^Subtitles/ }, { timeout: 5000 });
  expect(screen.getByRole("button", { name: /^Audio tracks/ })).toBeInTheDocument();
  expect(screen.queryByRole("slider", { name: /seek/i })).toBeNull();
  for (const name of [/^(play|pause)\b/i, /skip/i, /speed/i, /quality/i, /minimi[sz]e/i])
    expect(screen.queryByRole("button", { name }), String(name)).toBeNull();

  const video = document.querySelector("video")!;
  vi.mocked(HTMLMediaElement.prototype.play).mockClear();
  vi.mocked(HTMLMediaElement.prototype.pause).mockClear();
  const before = video.currentTime;
  for (const key of [" ", "k", "j", "l", "ArrowLeft", "ArrowRight", "5"])
    fireEvent.keyDown(document.body, { key });
  fireEvent.click(video);
  expect(HTMLMediaElement.prototype.play).not.toHaveBeenCalled();
  expect(HTMLMediaElement.prototype.pause).not.toHaveBeenCalled();
  expect(video.currentTime).toBe(before);

  fireEvent.pointerDown(screen.getByRole("button", { name: /^Subtitles/ }), { button: 0 });
  fireEvent.click(screen.getByRole("button", { name: /^Subtitles/ }));
  await screen.findByText("Delay");
  expect(screen.queryByText(/search|upload|translate|generate/i)).toBeNull();
});

it("follows the host out of playback and keeps the place until it is taken away", async () => {
  holdSeat();
  room = { ...room, phase: "playing", playback_state: "playing", can_start: true };
  answers["POST /playback/start"] = () =>
    problem(410, "playback_session_ended", { reason: "watch_party" });
  open("/party-guest");
  await screen.findByText("In the party", {}, { timeout: 5000 });
  await waitFor(() => expect(count("POST /playback/start")).toBe(1));
  expect(loadSeat()?.pass).toBe(PASS);

  delete answers["POST /playback/start"];
  await roomBecomes({ selection_revision: 2 });
  await waitFor(() => expect(document.querySelector("video")).not.toBeNull(), { timeout: 5000 });
  expect(
    sent.filter((entry) => entry.operation === "POST /playback/start").at(-1)!.body,
  ).toMatchObject({
    selection_revision: 2,
  });

  await roomBecomes({ phase: "lobby", can_start: false });
  await screen.findByText("Waiting for Sam to start");
  expect(document.querySelector("video")).toBeNull();
  expect(loadSeat()?.pass).toBe(PASS);

  await act(async () => sockets.at(-1)!.receive({ type: "guest_ended", reason: "removed" }));
  await screen.findByText("You were removed from the party");
  expect(loadSeat()).toBeNull();
}, 15_000);

it("shows the title the host stages next, and none while the party votes", async () => {
  holdSeat();
  let title: string | undefined = "Harbour Lights";
  answers["GET /session"] = () => {
    const session = guestSession();
    return json({ ...session, title: title && { ...session.title, title } });
  };
  open("/party-guest");
  await screen.findByRole("heading", { name: /Harbour Lights/ }, { timeout: 5000 });

  // Staging and voting keep the revision; only the generation moves.
  title = "Paper Moon";
  await roomBecomes({});
  await screen.findByRole("heading", { name: /Paper Moon/ });
  title = undefined;
  await roomBecomes({});
  await waitFor(() => expect(screen.queryByRole("heading", { name: /Paper Moon/ })).toBeNull());

  // A pause is no new title.
  await roomBecomes({ phase: "playing", selection_revision: 2 });
  await waitFor(() => expect(count("GET /session")).toBeGreaterThan(3));
  const reads = count("GET /session");
  await roomBecomes({ is_paused: true });
  await roomBecomes({ is_paused: false });
  expect(count("GET /session")).toBe(reads);
});

it.each([
  [
    "the party is over",
    () => problem(410, "watch_party_guest_ended", { reason: "room_ended" }),
    "The party has ended",
  ],
  [
    "guests were switched off",
    () => problem(410, "watch_party_guest_ended", { reason: "disabled" }),
    "Guest access is no longer available",
  ],
  [
    "the pass is unknown",
    () => problem(401, "invalid_token"),
    "Guest access is no longer available",
  ],
])("says why when %s", async (_name, refuse, text) => {
  holdSeat();
  answers["GET /session"] = refuse;
  open("/party-guest");
  await screen.findByText(text, {}, { timeout: 5000 });
  expect(loadSeat()).toBeNull();
});

it("uses the same pass again when the answer to joining was lost", async () => {
  answers["POST /claim"] = () => Promise.reject(new TypeError("offline"));
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Couldn't join. Check your connection and try again.");
  delete answers["POST /claim"];
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await screen.findByText("Waiting for Sam to start");
  const claims = sent.filter((entry) => entry.operation === "POST /claim");
  expect(claims).toHaveLength(2);
  expect(claims[1]!.body).toEqual(claims[0]!.body);
});

it("refuses an empty or overlong name without using the link, and lets it be corrected", async () => {
  open(`/party-guest#${INVITE}`);
  await join(" \u0007 ");
  expect(await screen.findByRole("alert")).toHaveTextContent("1 to 40 characters");
  await join("x".repeat(41));
  expect(count("POST /claim")).toBe(0);
  const name = "نور الهدى";
  fireEvent.change(screen.getByLabelText("Your name"), { target: { value: ` ${name} ` } });
  expect(screen.queryByRole("alert")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await waitFor(() => expect(count("POST /claim")).toBe(1));
  expect(sent.find((entry) => entry.operation === "POST /claim")!.body).toMatchObject({
    display_name: name,
  });
});

it("asks before giving up a place in another party", async () => {
  holdSeat();
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Leave your current party?");
  expect(count("POST /claim")).toBe(0);
  expect(loadSeat()?.pass).toBe(PASS);
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await waitFor(() => expect(count("DELETE /session")).toBe(1));
  expect(
    sent.find((entry) => entry.operation === "DELETE /session")!.headers.get("Authorization"),
  ).toBe(`Bearer ${PASS}`);
  expect(loadSeat()?.pass).not.toBe(PASS);
});

it("says so when the link no longer works", async () => {
  answers["POST /lookup"] = usedLink;
  open(`/party-guest#${INVITE}`);
  await screen.findByText("This link doesn't work", {}, { timeout: 5000 });
  expect(screen.queryByRole("button")).toBeNull();
});

it.each([
  ["live", undefined],
  ["not known to have ended", down],
])("offers the way back from a dead link while another place is %s", async (_state, session) => {
  holdSeat();
  answers["POST /lookup"] = usedLink;
  if (session) answers["GET /session"] = session;
  open(`/party-guest#${INVITE}`);
  const back = await screen.findByRole(
    "button",
    { name: "Return to your party" },
    { timeout: 4000 },
  );
  expect(screen.getByText("This link doesn't work")).toBeInTheDocument();
  expect(sockets).toHaveLength(0);
  delete answers["GET /session"];
  fireEvent.click(back);
  await screen.findByText("Waiting for Sam to start");
  expect(passes("POST /ws-ticket")).toEqual([PASS]);
});

it("offers no way back to a place that has ended", async () => {
  holdSeat();
  answers["POST /lookup"] = usedLink;
  answers["GET /session"] = ended;
  open(`/party-guest#${INVITE}`);
  await screen.findByText("This link doesn't work", {}, { timeout: 5000 });
  expect(screen.queryByRole("button")).toBeNull();
});

it("opens the party again from the link that was used to join it", async () => {
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Waiting for Sam to start");
  const { pass } = loadSeat()!;
  cleanup();
  answers["POST /lookup"] = usedLink;
  open(`/party-guest#${INVITE}`);
  await screen.findByText("Waiting for Sam to start", {}, { timeout: 5000 });
  expect(loadSeat()?.pass).toBe(pass);
  expect(count("DELETE /session")).toBe(0);
});

it("finds the place again after a reload when the answer to joining was lost", async () => {
  answers["POST /claim"] = () => Promise.reject(new TypeError("offline"));
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Couldn't join. Check your connection and try again.");
  cleanup();

  answers["POST /lookup"] = usedLink;
  answers["GET /session"] = down;
  open(`/party-guest#${INVITE}`);
  await screen.findByText("Couldn't open the party", {}, { timeout: 4000 });
  delete answers["GET /session"];
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  await screen.findByText("Waiting for Sam to start");
  expect(loadSeat()?.pass).toBe(
    sent.find((entry) => entry.operation === "POST /claim")!.body!.guest_pass,
  );
});

it("says the link is dead when the claim behind it never took", async () => {
  answers["POST /claim"] = () => Promise.reject(new TypeError("offline"));
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Couldn't join. Check your connection and try again.");
  cleanup();
  answers["POST /lookup"] = usedLink;
  answers["GET /session"] = () => problem(401, "invalid_token");
  open(`/party-guest#${INVITE}`);
  await screen.findByText("This link doesn't work", {}, { timeout: 5000 });
  expect(loadSeat()).toBeNull();
});

it.each([
  ["is busy", () => problem(429, "rate_limited"), /^Too many attempts/],
  ["fails", down, /^Couldn't join/],
  ["does not answer", () => Promise.reject(new TypeError("offline")), /^Couldn't join/],
])("keeps the current place when the server %s", async (_name, refuse, text) => {
  holdSeat();
  answers["GET /session"] = refuse;
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText(text);
  expect(count("POST /claim")).toBe(0);
  expect(loadSeat()?.pass).toBe(PASS);

  // The place is still there, and the new one is refused the same way.
  delete answers["GET /session"];
  answers["POST /claim"] = refuse;
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await screen.findByText("Leave your current party?");
  fireEvent.click(screen.getByRole("button", { name: "Join" }));
  await screen.findByText(text);
  expect(count("POST /claim")).toBe(1);
  expect(loadSeat()?.pass).toBe(PASS);
  expect(count("DELETE /session")).toBe(0);
});

it("joins without asking once the earlier place has ended", async () => {
  holdSeat();
  answers["GET /session"] = () => {
    delete answers["GET /session"];
    return ended();
  };
  open(`/party-guest#${INVITE}`);
  await join();
  await screen.findByText("Waiting for Sam to start");
  expect(loadSeat()?.pass).not.toBe(PASS);
});
