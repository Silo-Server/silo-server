import { act, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import authenticationRequired from "../../../contracts/api/v2/fixtures/authentication_required.json";

import {
  captureProfileRequestContext,
  getAccessToken,
  getProfileToken,
  refreshAuthentication,
  reportProfileUnverified,
  setAccessToken,
  setProfileToken,
} from "@/api/client";
import type { Profile } from "@/api/types";
import { wasSignedOut } from "@/lib/externalSignIn";
import {
  loadStoredImpersonationAdminSession,
  saveStoredImpersonationAdminSession,
} from "@/lib/impersonationSession";
import { queryClient } from "@/lib/query-client";
import { getProfileLaunchMode, setProfileLaunchMode } from "@/lib/profileLaunch";
import { rereadProfileChoice, storage } from "@/utils/storage";
import { AuthProvider, useAuth } from "./useAuth";

// The real session client runs underneath, so the stored profile, its PIN
// proof, and the refresh token are the browser's actual state.

const account = { id: "1", username: "laura", email: "", role: "user", permissions: [] };

function v2Profile(id: string, hasPin: boolean) {
  return {
    id,
    name: id,
    has_pin: hasPin,
    is_child: false,
    is_primary: id === "parent",
    allowed_library_ids: [],
  };
}

const parent = { id: "parent", name: "parent", has_pin: true } as Profile;

function createServer(profiles: ReturnType<typeof v2Profile>[]) {
  const operations: string[] = [];
  const refusedAccessTokens = new Set<string>();
  let refreshes = 0;
  const fetchImpl = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const raw = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
    const url = new URL(raw, "http://silo.test");
    const operation = `${(init?.method ?? "GET").toUpperCase()} ${url.pathname}`;
    operations.push(operation);
    const json = (body: unknown) =>
      new Response(JSON.stringify(body), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    switch (operation) {
      case "GET /api/v2/system/setup":
        return json({ needs_setup: false, wizard_completed: true });
      case "GET /api/v2/auth/providers":
        return json({ items: [] });
      case "POST /api/v2/auth/refresh":
        refreshes += 1;
        return json({
          access_token: `access-${refreshes}`,
          refresh_token: "refresh-2",
          expires_in: 3600,
        });
      case "GET /api/v2/account/me": {
        const bearer = new Headers(init?.headers).get("Authorization")?.replace("Bearer ", "");
        if (!bearer || !refusedAccessTokens.has(bearer)) return json(account);
        return new Response(JSON.stringify(authenticationRequired), {
          status: 401,
          headers: { "Content-Type": "application/problem+json" },
        });
      }
      case "GET /api/v2/profiles":
        return json({ items: profiles, avatar_upload_enabled: false });
      default:
        return new Response(null, { status: 404 });
    }
  }) as unknown as typeof fetch;
  return { fetch: fetchImpl, operations, refusedAccessTokens };
}

function Probe() {
  const { user, profile, loading, selectProfile, clearProfile, logout } = useAuth();
  return (
    <>
      <div data-testid="auth">
        {`${loading ? "restoring" : "restored"}:${user?.username ?? "none"}:${profile?.id ?? "none"}`}
      </div>
      <button type="button" onClick={() => selectProfile(parent, "pin-proof")}>
        pick parent
      </button>
      <button type="button" onClick={() => selectProfile(kid)}>
        pick kid
      </button>
      <button type="button" onClick={clearProfile}>
        switch profile
      </button>
      <button type="button" onClick={logout}>
        sign out
      </button>
    </>
  );
}

const kid = { id: "kid", name: "kid", has_pin: false } as Profile;

function launch() {
  return render(
    <MemoryRouter>
      <AuthProvider>
        <Probe />
      </AuthProvider>
    </MemoryRouter>,
  );
}

async function restored() {
  await waitFor(() => expect(screen.getByTestId("auth")).toHaveTextContent(/^restored:laura:/));
}

function click(name: string) {
  act(() => screen.getByRole("button", { name }).click());
}

/** The browser as an earlier tab left it: signed in, with a PIN profile remembered. */
function rememberParentProfile() {
  localStorage.setItem(storage.KEYS.PROFILE_ID, parent.id);
  localStorage.setItem(storage.KEYS.CURRENT_PROFILE, JSON.stringify(parent));
  localStorage.setItem(storage.KEYS.PROFILE_TOKEN, "pin-proof");
  rereadProfileChoice();
}

/** Another open tab picks a profile: it writes the browser's remembered choice. */
function pickInAnotherTab(profile: Profile, proof: string | null) {
  localStorage.setItem(storage.KEYS.PROFILE_ID, profile.id);
  localStorage.setItem(storage.KEYS.CURRENT_PROFILE, JSON.stringify(profile));
  if (proof === null) localStorage.removeItem(storage.KEYS.PROFILE_TOKEN);
  else localStorage.setItem(storage.KEYS.PROFILE_TOKEN, proof);
}

const EPOCH_KEY = "silo-profile-epoch";

/**
 * Another open tab signs in (`refreshToken`) or out (null). It sends one
 * storage event per write, in the order the provider writes them.
 */
function changeSessionInAnotherTab(refreshToken: string | null, epoch: string) {
  const write = (key: string, value: string | null) => {
    if (value === null) localStorage.removeItem(key);
    else localStorage.setItem(key, value);
    window.dispatchEvent(new StorageEvent("storage", { key, newValue: value }));
  };
  act(() => {
    write(storage.KEYS.REFRESH_TOKEN, refreshToken);
    write(storage.KEYS.PROFILE_ID, null);
    write(storage.KEYS.PROFILE_TOKEN, null);
    write(storage.KEYS.CURRENT_PROFILE, null);
    write(EPOCH_KEY, epoch);
  });
}

function rememberedProfile() {
  return [storage.KEYS.PROFILE_ID, storage.KEYS.PROFILE_TOKEN].map((key) =>
    localStorage.getItem(key),
  );
}

/**
 * Tabs share localStorage and each has its own sessionStorage. A tab is
 * simulated by swapping sessionStorage contents in and out.
 */
function saveTab(): Record<string, string> {
  const tab: Record<string, string> = {};
  for (let i = 0; i < sessionStorage.length; i++) {
    const key = sessionStorage.key(i) as string;
    tab[key] = sessionStorage.getItem(key) as string;
  }
  return tab;
}

function enterTab(tab: Record<string, string>) {
  sessionStorage.clear();
  for (const [key, value] of Object.entries(tab)) sessionStorage.setItem(key, value);
  // A loading tab reads the profile and its PIN proof into memory, as the
  // modules do when they start. Writing the proof back leaves it unchanged.
  rereadProfileChoice();
  setAccessToken(null);
  setProfileToken(storage.get(storage.KEYS.PROFILE_TOKEN));
}

describe("AuthProvider profile at launch", () => {
  let server: ReturnType<typeof createServer>;

  beforeEach(() => {
    localStorage.clear();
    sessionStorage.clear();
    queryClient.clear();
    setAccessToken(null);
    setProfileToken(null);
    sessionStorage.clear();
    server = createServer([v2Profile("parent", true), v2Profile("kid", false)]);
    vi.stubGlobal("fetch", server.fetch);
    localStorage.setItem(storage.KEYS.REFRESH_TOKEN, "refresh");
  });

  afterEach(() => {
    queryClient.clear();
    setAccessToken(null);
    setProfileToken(null);
    vi.unstubAllGlobals();
  });

  it("reopens the last profile with its PIN proof by default", async () => {
    rememberParentProfile();
    setProfileToken("pin-proof");

    launch();
    await restored();

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
    expect(getProfileToken()).toBe("pin-proof");
    expect(localStorage.getItem(storage.KEYS.PROFILE_TOKEN)).toBe("pin-proof");
  });

  it("keeps an open tab on its profile when another tab picks one", async () => {
    const tab = launch();
    await restored();
    click("pick kid");

    pickInAnotherTab(parent, "pin-proof");

    // This tab still shows the kid profile, so its requests stay the kid's.
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:kid");
    const context = captureProfileRequestContext()!;
    expect(context).toMatchObject({ profileId: "kid", profileToken: null });

    // The server refusing this tab's profile does not forget the other tab's.
    act(() => reportProfileUnverified("kid", null, context));
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
    expect(rememberedProfile()).toEqual(["parent", "pin-proof"]);

    // Picking here makes it the last choice, without the other tab's proof.
    click("pick kid");
    expect(rememberedProfile()).toEqual(["kid", null]);

    // A reload opens on the last profile picked anywhere in the browser.
    pickInAnotherTab(parent, "pin-proof");
    tab.unmount();
    enterTab(saveTab());
    launch();
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
    expect(getProfileToken()).toBe("pin-proof");
  });

  it("does not take back the remembered profile when its restore ends after another pick", async () => {
    rememberParentProfile();
    setProfileToken("pin-proof");

    launch();
    pickInAnotherTab(kid, null);
    await restored();

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
    expect(captureProfileRequestContext()).toMatchObject({
      profileId: "parent",
      profileToken: "pin-proof",
    });
    expect(rememberedProfile()).toEqual(["kid", null]);
  });

  it("follows another tab's sign-out, then its sign-in to the same account", async () => {
    rememberParentProfile();
    setProfileToken("pin-proof");
    launch();
    await restored();

    // Its action was offered to the account this tab is about to leave.
    toast("Removed", { action: { label: "Undo", onClick: () => {} } });
    expect(toast.getToasts()).toHaveLength(1);
    changeSessionInAnotherTab(null, "signed-out");
    expect(toast.getToasts()).toHaveLength(0);
    await waitFor(() => expect(screen.getByTestId("auth")).toHaveTextContent("restored:none:none"));
    // The login page must not send this tab back through single sign-on.
    expect(wasSignedOut()).toBe(true);
    expect(getProfileToken()).toBeNull();

    changeSessionInAnotherTab("refresh-9", "signed-in");
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
    expect(wasSignedOut()).toBe(false);
    // Following sets nothing off in the other tab.
    expect(localStorage.getItem(EPOCH_KEY)).toBe("signed-in");
    const exchanges = server.operations.filter((name) => name === "POST /api/v2/auth/refresh");
    expect(exchanges).toHaveLength(2);
  });

  it("keeps its account and profile beside another tab's session until its own is refused", async () => {
    launch();
    await restored();
    click("pick kid");
    const accountReads = () =>
      server.operations.filter((name) => name === "GET /api/v2/account/me").length;

    // As when an administrator starts viewing as a user in the other tab.
    changeSessionInAnotherTab("refresh-viewed", "viewing");
    pickInAnotherTab(parent, "pin-proof");
    await waitFor(() => expect(accountReads()).toBe(2));
    await act(async () => {});

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:kid");
    const context = captureProfileRequestContext()!;
    expect(context).toMatchObject({ profileId: "kid", profileToken: null });
    act(() => reportProfileUnverified("kid", null, context));
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
    click("pick kid");
    expect(rememberedProfile()).toEqual(["parent", "pin-proof"]);
    expect(localStorage.getItem(storage.KEYS.REFRESH_TOKEN)).toBe("refresh-viewed");

    server.refusedAccessTokens.add("access-1");
    changeSessionInAnotherTab("refresh-9", "signed-in");
    await waitFor(() =>
      expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none"),
    );
    expect(localStorage.getItem(EPOCH_KEY)).toBe("signed-in");
  });

  it("keeps its profile when the refusal is for a token it has renewed since", async () => {
    launch();
    await restored();
    click("pick kid");
    let refuse!: (response: Response) => void;
    vi.mocked(server.fetch).mockImplementationOnce(
      () => new Promise<Response>((resolve) => (refuse = resolve)),
    );

    changeSessionInAnotherTab("refresh-9", "viewing-ended");
    await act(async () => {
      expect(await refreshAuthentication()).toBe(true);
    });
    await act(async () => {
      refuse(
        new Response(JSON.stringify(authenticationRequired), {
          status: 401,
          headers: { "Content-Type": "application/problem+json" },
        }),
      );
      await new Promise((resolve) => setTimeout(resolve));
    });

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:kid");
  });

  it("keeps its profile when its expired token can be renewed from its own stored session", async () => {
    launch();
    await restored();
    click("pick kid");
    const own = (name: string) => `${name}.${btoa('{"session_id":"s1","user_id":1}')}.sig`;
    setAccessToken(own("access"));
    server.refusedAccessTokens.add(own("access"));

    // An administrator viewed as a user in the other tab and ended it.
    changeSessionInAnotherTab(own("refresh"), "viewing-ended");
    await waitFor(() => expect(getAccessToken()).toBe("access-2"));
    await act(async () => {});

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:kid");
  });

  it("tells other tabs about a sign-out only once all of it is stored", async () => {
    rememberParentProfile();
    launch();
    await restored();
    saveStoredImpersonationAdminSession({
      accessToken: "access-admin",
      refreshToken: "refresh-admin",
      returnPath: "/",
    });
    const seen: unknown[] = [];
    const setItem = Storage.prototype.setItem;
    const spy = vi.spyOn(Storage.prototype, "setItem").mockImplementation(function (
      this: Storage,
      key,
      value,
    ) {
      if (key === EPOCH_KEY) {
        seen.push([
          localStorage.getItem(storage.KEYS.REFRESH_TOKEN),
          loadStoredImpersonationAdminSession(),
          ...rememberedProfile(),
        ]);
      }
      setItem.call(this, key, value);
    });

    try {
      click("sign out");
    } finally {
      spy.mockRestore();
    }

    expect(seen).toEqual([[null, null, null, null]]);
  });

  it("asks who is watching in a new tab without a PIN proof, keeping the sign-in", async () => {
    setProfileLaunchMode("ask");
    rememberParentProfile();

    launch();
    await restored();

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
    // Choosing the PIN profile needs its PIN: this tab has no proof.
    expect(storage.get(storage.KEYS.PROFILE_ID)).toBeNull();
    expect(storage.get(storage.KEYS.PROFILE_TOKEN)).toBeNull();
    expect(localStorage.getItem(storage.KEYS.REFRESH_TOKEN)).toBe("refresh-2");
  });

  it("keeps the profile chosen in this tab across a reload", async () => {
    setProfileLaunchMode("ask");

    const first = launch();
    await restored();
    click("pick parent");
    first.unmount();
    enterTab(saveTab());

    launch();
    await restored();

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
    expect(getProfileToken()).toBe("pin-proof");
  });

  it("asks again on reload while nobody has picked yet", async () => {
    setProfileLaunchMode("ask");
    const first = launch();
    await restored();
    first.unmount();
    enterTab(saveTab());

    launch();
    await restored();

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
  });

  it("leaves the profile of an open tab alone when another tab launches", async () => {
    setProfileLaunchMode("ask");
    const a = launch();
    await restored();
    click("pick parent");
    a.unmount();
    const tabA = saveTab();

    enterTab({});
    const b = launch();
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
    expect(getProfileToken()).toBeNull();
    click("pick kid");
    click("switch profile");
    b.unmount();

    enterTab(tabA);
    expect(storage.get(storage.KEYS.PROFILE_ID)).toBe("parent");
    expect(storage.get(storage.KEYS.PROFILE_TOKEN)).toBe("pin-proof");
    launch();
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
  });

  it("signing out in one tab clears the profile in every tab", async () => {
    setProfileLaunchMode("ask");
    const a = launch();
    await restored();
    click("pick parent");
    a.unmount();
    const tabA = saveTab();

    // Tab B opened before the switch to "ask" shares the remembered profile.
    enterTab({ "silo-profile-scope": "shared" });
    rememberParentProfile();
    const b = launch();
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
    click("sign out");
    await waitFor(() => expect(screen.getByTestId("auth")).toHaveTextContent(":none:none"));
    b.unmount();

    expect(localStorage.getItem(storage.KEYS.PROFILE_ID)).toBeNull();
    expect(localStorage.getItem(storage.KEYS.PROFILE_TOKEN)).toBeNull();
    enterTab(tabA);
    expect(storage.get(storage.KEYS.PROFILE_ID)).toBeNull();
    expect(storage.get(storage.KEYS.PROFILE_TOKEN)).toBeNull();
    expect(storage.get(storage.KEYS.CURRENT_PROFILE)).toBeNull();
  });

  it("switching to ask keeps the current tab's profile; switching back remembers it", async () => {
    const first = launch();
    await restored();
    click("pick parent");
    setProfileLaunchMode("ask");
    first.unmount();
    enterTab(saveTab());

    // The setting applies to new tabs: this one reloads into its profile.
    const reloaded = launch();
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:parent");
    reloaded.unmount();

    // A new tab picks the kid profile, then switches back to remembering.
    enterTab({});
    const tab = launch();
    await restored();
    click("pick kid");
    setProfileLaunchMode("remember");
    expect(getProfileLaunchMode()).toBe("remember");
    expect(localStorage.getItem(storage.KEYS.PROFILE_ID)).toBe("kid");
    expect(localStorage.getItem(storage.KEYS.PROFILE_TOKEN)).toBeNull();
    tab.unmount();

    enterTab({});
    launch();
    await restored();
    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:kid");
  });

  it("shows the picker even for a lone unlocked profile when asked", async () => {
    vi.unstubAllGlobals();
    server = createServer([v2Profile("solo", false)]);
    vi.stubGlobal("fetch", server.fetch);
    setProfileLaunchMode("ask");

    launch();
    await restored();
    await act(async () => {});

    expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:none");
    expect(server.operations).not.toContain("GET /api/v2/profiles");
  });

  it("still selects a lone unlocked profile by itself when remembering", async () => {
    vi.unstubAllGlobals();
    server = createServer([v2Profile("solo", false)]);
    vi.stubGlobal("fetch", server.fetch);

    launch();

    await waitFor(() =>
      expect(screen.getByTestId("auth")).toHaveTextContent("restored:laura:solo"),
    );
  });
});
