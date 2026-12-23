/**
 * What one person leaves behind for the next one in the same tab. The whole
 * app runs on the browser's own history against the fake server; only the page
 * chrome and the pages' contents are stand-ins. Each case boots and signs in
 * the app, so the file takes several seconds.
 */
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { useLocation, useNavigate } from "react-router";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import getCurrentUserOk from "../../../contracts/api/v2/fixtures/get_current_user_ok.json";
import getHomeLayoutOk from "../../../contracts/api/v2/fixtures/get_home_layout_ok.json";
import listProfilesOk from "../../../contracts/api/v2/fixtures/list_profiles_ok.json";
import type { components } from "@/api/v2/schema";
import type { useAuth as UseAuth } from "@/hooks/useAuth";
import { storage } from "@/utils/storage";
import { advanceClock, createFakeServer, settle, type FakeServer } from "./requestBudget";

const SEARCH = "/catalog?source=query&q=surprise+party";

// The app of the current page load; see load().
let useAuth: typeof UseAuth;

function Page({ name }: { name: string }) {
  const { profile } = useAuth();
  const location = useLocation();
  return (
    <p data-testid="page">{`${name} for ${profile?.name}: ${location.pathname}${location.search}`}</p>
  );
}

// The sidebar's own actions, without the sidebar.
function Shell({ children }: { children: ReactNode }) {
  const { clearProfile, logout } = useAuth();
  const navigate = useNavigate();
  return (
    <>
      <button
        onClick={() => {
          clearProfile();
          navigate("/profiles");
        }}
      >
        Switch profile
      </button>
      <button onClick={logout}>Log out</button>
      <button onClick={() => navigate(SEARCH)}>Search</button>
      <button onClick={() => navigate("/calendar")}>Calendar</button>
      {children}
    </>
  );
}

vi.mock("@/components/Layout", () => ({ default: Shell }));
vi.mock("@/pages/Home", () => ({ default: () => <Page name="Home" /> }));
vi.mock("@/pages/Catalog", () => ({ default: () => <Page name="Search" /> }));
vi.mock("@/pages/Calendar", () => ({ default: () => <Page name="Calendar" /> }));
vi.mock("@/components/AdminLayout", () => ({ default: () => <Page name="Admin" /> }));
vi.mock("@/lib/routeChunkPrefetch", () => ({
  prefetchRouteChunks: () => () => {},
  scheduleWhenIdle: () => () => {},
}));
vi.mock("@/player/hooks/useCodecDetection", async () => {
  const actual = await vi.importActual<typeof import("@/player/hooks/useCodecDetection")>(
    "@/player/hooks/useCodecDetection",
  );
  return { ...actual, prewarmCodecDetection: () => Promise.resolve() };
});

class InertWebSocket extends EventTarget {
  readonly readyState = 0;
  send() {}
  close() {}
}

type ProfileFixture = components["schemas"]["Profile"];
const template = listProfilesOk.items[0]! as ProfileFixture;
const profileOf = (id: string, name: string, isPrimary: boolean): ProfileFixture => ({
  ...template,
  id,
  name,
  is_primary: isPrimary,
  has_pin: false,
});

const ACCOUNTS = {
  laura: { id: 1, profiles: [profileOf("p-ana", "Ana", true), profileOf("p-ben", "Ben", false)] },
  sam: { id: 2, profiles: [profileOf("p-sam", "Sam", true), profileOf("p-kim", "Kim", false)] },
  admin: { id: 3, profiles: [profileOf("p-ada", "Ada", true), profileOf("p-leo", "Leo", false)] },
};
type AccountName = keyof typeof ACCOUNTS;

let server: FakeServer;
let signedInAs: AccountName;
/** An administrator is viewing as the account. */
let viewedByAdmin = false;

const account = () => ({
  ...getCurrentUserOk,
  id: String(ACCOUNTS[signedInAs].id),
  username: signedInAs,
  role: signedInAs === "admin" ? "admin" : "user",
  impersonation: viewedByAdmin
    ? { active: true, impersonator_user_id: "3", impersonator_username: "admin" }
    : null,
});

function serverRoutes() {
  return {
    "GET /api/v2/system/setup": { body: { needs_setup: false, wizard_completed: true } },
    "GET /api/v2/auth/providers": { body: { items: [] } },
    "GET /api/v2/auth/signup": { body: { enabled: true } },
    "GET /api/v2/capabilities/password-reset": { body: { revision: "r", state: "disabled" } },
    "GET /api/v2/theme/branding": { body: {} },
    "GET /api/v2/account/me": () => ({ body: account() }),
    "POST /api/v2/auth/login": () => ({ body: { ...server.issueTokens(), user: account() } }),
    "POST /api/v2/auth/signup": () => ({ body: { ...server.issueTokens(), user: account() } }),
    "POST /api/v2/auth/logout": { status: 204 },
    "POST /api/v2/auth/impersonation/end": () => {
      signedInAs = "admin";
      viewedByAdmin = false;
      return { status: 204 };
    },
    "GET /api/v2/profiles": () => ({
      body: { ...listProfilesOk, items: ACCOUNTS[signedInAs].profiles },
    }),
    "GET /api/v2/user/libraries": { body: { items: [] } },
    "GET /api/v2/home/layout": { body: getHomeLayoutOk },
    "GET /api/v2/onboarding/state": {
      body: { tour_id: "welcome", done: true },
      headers: { ETag: '"onboarding-1"' },
    },
  };
}

async function quiet() {
  for (let wave = 0; wave < 20; wave += 1) {
    await settle(server);
    if (server.pendingCount() === 0) return;
    server.releaseWave();
  }
}

async function press(name: string) {
  fireEvent.click(screen.getByText(name, { selector: "button, button *, a" }));
  await quiet();
}

/**
 * The app's modules, lazy routes and their text included, so settle() has only
 * requests to wait for.
 */
function importApp() {
  return Promise.all([
    import("@/App"),
    import("@/hooks/useAuth"),
    import("@/pages/Login"),
    import("@/pages/Profiles"),
    import("@/pages/Signup"),
    import("@/i18n").then(({ ensureExtraMessages }) => ensureExtraMessages()),
  ]);
}

/**
 * A page load, at `address` or as a reload. The app is imported again: what it
 * kept in memory does not survive a real one either.
 */
async function load(address?: string) {
  cleanup();
  vi.resetModules();
  if (address) window.history.pushState(null, "", address);
  const [{ default: App }, auth] = await importApp();
  useAuth = auth.useAuth;
  render(<App />);
  await quiet();
}

function fill(fields: Record<string, string>) {
  for (const [label, value] of Object.entries(fields)) {
    fireEvent.change(screen.getByLabelText(label), { target: { value } });
  }
}

async function signIn(account: AccountName) {
  signedInAs = account;
  fill({ Username: account, Password: "example" });
  await press("Sign in");
}

async function createAccount(account: AccountName) {
  signedInAs = account;
  fill({
    Username: account,
    Email: `${account}@example.test`,
    Password: "example-password",
    "Confirm password": "example-password",
    "Invite code": "example",
  });
  await press("Create account");
}

async function back() {
  window.history.back();
  // jsdom moves on timers of its own, which settling alone does not run.
  await advanceClock(10);
  await quiet();
}

const address = () => `${window.location.pathname}${window.location.search}`;
const page = () => screen.getByTestId("page").textContent;

describe("the page left behind when someone else takes over", () => {
  // Transforming the whole app for the first time can outlast a test's own limit.
  beforeAll(async () => {
    await importApp();
  }, 60_000);

  beforeEach(async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval"] });
    localStorage.clear();
    sessionStorage.clear();
    server = createFakeServer(serverRoutes());
    vi.stubGlobal("fetch", server.fetch);
    vi.stubGlobal("WebSocket", InertWebSocket);
    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: false,
      media: query,
      addEventListener: () => {},
      removeEventListener: () => {},
    }));
    // Ana, on her own search.
    await load("/");
    await signIn("laura");
    await press("Ana");
    await press("Search");
    expect(page()).toBe(`Search for Ana: ${SEARCH}`);
  });

  afterEach(() => {
    viewedByAdmin = false;
    cleanup();
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  it("opens Home for another profile and never shows the search in the picker's address", async () => {
    await press("Switch profile");
    expect(address()).toBe("/profiles");
    await press("Ben");
    expect(page()).toBe("Home for Ben: /");
  });

  it("returns the same profile to its page, a reload of the picker included", async () => {
    await press("Switch profile");
    await load();
    await press("Ana");
    expect(page()).toBe(`Search for Ana: ${SEARCH}`);
  });

  it("opens Home for another account after a sign-out", async () => {
    await press("Log out");
    expect(address()).toBe("/login");
    await signIn("sam");
    await press("Kim");
    expect(page()).toBe("Home for Kim: /");
  });

  it("returns the same person to their page after signing in again", async () => {
    await press("Log out");
    await signIn("laura");
    await press("Ana");
    expect(page()).toBe(`Search for Ana: ${SEARCH}`);
  });

  it("opens Home when Back reaches a page the previous profile was on", async () => {
    await press("Calendar");
    await press("Switch profile");
    await press("Ben");
    await back();
    expect(address()).toBe("/profiles");
    // Ana's calendar, then her search.
    for (let step = 0; step < 2; step += 1) {
      await back();
      expect(page()).toBe("Home for Ben: /");
    }
  });

  it("opens Home when a reload finds another profile chosen meanwhile", async () => {
    // Another tab switched the browser to Ben.
    const ben = ACCOUNTS.laura.profiles[1]!;
    localStorage.setItem(storage.KEYS.PROFILE_ID, ben.id);
    localStorage.setItem(storage.KEYS.CURRENT_PROFILE, JSON.stringify(ben));
    await load();
    expect(page()).toBe("Home for Ben: /");
  });

  it("opens Home for someone else when the session had ended before a reload", async () => {
    server.revokeSessions();
    await load();
    expect(address()).toBe("/login");
    await signIn("sam");
    await press("Kim");
    expect(page()).toBe("Home for Kim: /");
  });

  it("returns the same person to their page when the session had ended before a reload", async () => {
    server.revokeSessions();
    await load();
    await signIn("laura");
    await press("Ana");
    expect(page()).toBe(`Search for Ana: ${SEARCH}`);
  });

  // A reload that overlaps the end of the session, or Enter in the address bar.
  it("opens Home for someone else when the address is loaded again without its history", async () => {
    server.revokeSessions();
    await load(SEARCH);
    expect(address()).toBe("/login");
    await signIn("sam");
    await press("Kim");
    expect(page()).toBe("Home for Kim: /");
  });

  it("still opens a link followed while signed out, once", async () => {
    await press("Log out");
    await load("/calendar?week=2026-12-21");
    expect(address()).toBe(`/login?redirect=${encodeURIComponent("/calendar?week=2026-12-21")}`);
    await signIn("sam");
    await press("Kim");
    expect(page()).toBe("Calendar for Kim: /calendar?week=2026-12-21");

    await press("Switch profile");
    await press("Sam");
    await back();
    expect(address()).toBe("/profiles");
    await back();
    expect(page()).toBe("Home for Sam: /");
  });

  it.each([
    ["creating an account", createAccount],
    [
      "turning back from sign-up to sign in",
      async (account: AccountName) => {
        await press("Sign in");
        await signIn(account);
      },
    ],
  ])("leaves no opened link behind after %s", async (_way, enter) => {
    const link = "/calendar?week=2026-12-21";
    await press("Log out");
    await load(link);
    await press("Sign up");
    expect(address()).toBe(`/signup?redirect=${encodeURIComponent(link)}`);
    expect(screen.getByLabelText("Invite code")).toBeInTheDocument();
    await enter("sam");
    await press("Kim");
    expect(page()).toBe(`Calendar for Kim: ${link}`);

    await press("Switch profile");
    await press("Sam");
    await back();
    expect(address()).toBe("/profiles");
    // Kim's page, then the sign-up and sign-in pages that led to it.
    for (let step = 0; step < 4; step += 1) {
      await back();
      expect(address()).not.toContain("calendar");
    }
  });

  it("returns an administrator who ends View as user to where they started it", async () => {
    await press("Log out");
    const { access_token: accessToken, refresh_token: refreshToken } = server.issueTokens();
    localStorage.setItem(
      "impersonation_admin_session",
      JSON.stringify({ accessToken, refreshToken, returnPath: "/admin/users/2" }),
    );
    storage.set(storage.KEYS.REFRESH_TOKEN, server.issueTokens().refresh_token);
    signedInAs = "sam";
    viewedByAdmin = true;
    await load("/calendar");
    await press("Kim");
    expect(page()).toBe("Calendar for Kim: /calendar");

    await press("End session");
    await press("Ada");
    expect(page()).toBe("Admin for Ada: /admin/users/2");
  });
});
