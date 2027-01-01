/**
 * The sidebar's Requests entry and the request pages' guard while the server
 * is still being asked: the entry keeps its place for the person who had it,
 * and nothing behind it mounts before access is confirmed.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { Link, MemoryRouter, Route, Routes } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import listMyRequestsOk from "../../contracts/api/v2/fixtures/list_my_requests_ok.json";
import listProfilesOk from "../../contracts/api/v2/fixtures/list_profiles_ok.json";
import requestStatusOk from "../../contracts/api/v2/fixtures/request_status_ok.json";
import type { Profile, RequestSettings, User } from "@/api/types";
import { V2ProblemError, V2TimeoutError } from "@/api/v2/request";
import { listMyMediaRequestsV2 } from "@/api/v2/requests";
import type { useAuth } from "@/hooks/useAuth";

type Person = Pick<ReturnType<typeof useAuth>, "user" | "profile">;

const mocks = vi.hoisted(() => ({
  auth: null as unknown,
  answers: {} as Record<string, Promise<unknown>>,
  minePage: null as ((cursor: string | undefined) => unknown) | null,
  statusReads: 0,
  called: vi.fn(),
}));

// Without the real module: loading it would load the profile hook against the
// real session, as the two import each other through Live TV.
vi.mock("@/hooks/useAuth", () => ({
  AuthProvider: () => null,
  useAuth: () => mocks.auth,
  useOptionalAuth: () => mocks.auth,
}));

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: (
    operation: string,
    options?: { query?: { cursor?: string }; onResponse?: (response: Response) => void },
  ) => {
    mocks.called(operation);
    if (operation === "GET /api/v2/requests/status") mocks.statusReads++;
    const answer =
      operation === "GET /api/v2/requests/mine" && mocks.minePage
        ? Promise.resolve(mocks.minePage(options?.query?.cursor))
        : (mocks.answers[operation] ?? new Promise(() => {}));
    if (!options?.onResponse) return answer;
    return answer.then((body) => {
      options.onResponse?.(new Response(null, { headers: { ETag: '"saved-settings"' } }));
      return body;
    });
  },
}));

import { RequireRequestsEnabled } from "@/App";
import { ProfileEditorDialog } from "@/components/profiles/ProfileEditorDialog";
import { invalidateAccessDependentState } from "@/components/realtimeCatalogInvalidation";
import { setAccessToken, setProfileId } from "@/api/client";
import { useUpdateRequestSettings } from "@/hooks/queries/admin/requests";
import { useUpdateAdminUserProfile } from "@/hooks/queries/admin/userProfiles";
import { adminKeys, profileKeys, requestKeys } from "@/hooks/queries/keys";
import { useProfiles, useUpdateProfile } from "@/hooks/queries/profiles";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useCanRequest, useRequestsEntryShown } from "@/hooks/useCanRequest";
import { personId } from "@/lib/pageOwner";
import { queryClient as productionQueryClient } from "@/lib/query-client";
import Requests from "@/pages/Requests";
import { requestsEntryHint } from "@/utils/storage";

const STATUS = "GET /api/v2/requests/status";
const PROFILES = "GET /api/v2/profiles";
const MINE = "GET /api/v2/requests/mine";

function historyPageProblem(status: number) {
  return new V2ProblemError(MINE, {
    type: "about:blank",
    title: `HTTP ${status}`,
    status,
    detail: `The server returned ${status}.`,
    instance: "/api/v2/requests/mine",
  });
}

const allowed = { ...requestStatusOk, watchlist_titles_supported: true };
/** The account may not request; discovery stays open to it. */
const accountRefused = { ...allowed, allowed: false };
/** The household manager blocked the profile, which closes discovery too. */
const profileBlocked = { ...accountRefused, watchlist_titles_supported: false };
const off = { ...profileBlocked, state: "disabled", requests_enabled: false };
const household = (
  requestsAllowed: boolean,
  updatedAt?: string,
  fields?: Partial<(typeof listProfilesOk.items)[number]>,
) => ({
  ...listProfilesOk,
  items: [
    {
      ...listProfilesOk.items[0],
      id: "p-1",
      requests_allowed: requestsAllowed,
      ...(updatedAt && { updated_at: updatedAt }),
      ...fields,
    },
  ],
});
const ownRequests = listMyRequestsOk.items.map((item) => ({
  ...item,
  requested_by_profile_id: "p-1",
}));

function person(
  userId: number,
  profileId: string,
  impersonatorId?: number,
  savedRequestsAllowed = true,
): Person {
  return {
    user: {
      id: userId,
      impersonation: impersonatorId && { active: true, impersonator_user_id: impersonatorId },
    } as User,
    // As saved when the profile was chosen, before any later change.
    profile: {
      id: profileId,
      name: profileId,
      requests_allowed: savedRequestsAllowed,
      updated_at: listProfilesOk.items[0]?.updated_at ?? "2026-01-01T00:00:00Z",
    } as Profile,
  };
}

function answer(operation: string, body: unknown) {
  mocks.answers[operation] = Promise.resolve(body);
}

/** Leaves an operation unanswered until one of the returned functions is called. */
function hold(operation: string) {
  let answerHeld!: (body: unknown) => void;
  let fail!: (error: Error) => void;
  mocks.answers[operation] = new Promise((resolve, reject) => {
    answerHeld = resolve;
    fail = reject;
  });
  // It can fail before anything asks for it.
  mocks.answers[operation].catch(() => {});
  return { answer: answerHeld, fail: () => fail(new Error("offline")) };
}

/** The sidebar's entry and the search, next to the household list the sidebar also reads. */
function Shell() {
  useProfiles();
  const shown = useRequestsEntryShown();
  const { discoveryEnabled } = useCanRequest();
  return (
    <>
      {shown && <Link to="/real-hub">Requests entry</Link>}
      <Link to="/title">Title link</Link>
      {discoveryEnabled && <p>search offers requests</p>}
    </>
  );
}

/** A page load: nothing cached, only what this browser stored. */
function load(
  path: string,
  // Like the app's client, it refetches on focus only where a query asks to.
  queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, refetchOnWindowFocus: false } },
  }),
) {
  const tree = () => (
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[path]}>
        <Shell />
        <Routes>
          <Route
            path="/requests"
            element={
              <RequireRequestsEnabled allowBlockedProfile>
                <p>hub</p>
              </RequireRequestsEnabled>
            }
          />
          <Route
            path="/real-hub"
            element={
              <RequireRequestsEnabled allowBlockedProfile>
                <Requests />
              </RequireRequestsEnabled>
            }
          />
          <Route
            path="/title"
            element={
              <RequireRequestsEnabled>
                <p>title page</p>
              </RequireRequestsEnabled>
            }
          />
          <Route path="/" element={<p>home</p>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>
  );
  const view = render(tree());
  return {
    unmount: view.unmount,
    queryClient,
    /** Changes the person in place, leaving the last one's answers cached. */
    become: (next: Person) => {
      mocks.auth = next;
      view.rerender(tree());
    },
  };
}

const entry = () => screen.queryByText("Requests entry");
const tryAgain = () => screen.findByRole("button", { name: "Try again" });

describe("Requests while access is checked", () => {
  beforeEach(async () => {
    localStorage.clear();
    sessionStorage.clear();
    setAccessToken("synthetic-access");
    setProfileId("p-1");
    // The person was here before, with requests available.
    mocks.auth = person(1, "p-1");
    mocks.answers = {};
    mocks.minePage = null;
    mocks.called.mockClear();
    answer(STATUS, allowed);
    answer(PROFILES, household(true));
    const visit = load("/");
    await screen.findByText("Requests entry");
    visit.unmount();
  });

  afterEach(() => vi.unstubAllGlobals());

  it("keeps the entry in place, and opens the page only once access is confirmed", async () => {
    const status = hold(STATUS);
    load("/requests");
    expect(entry()).toBeInTheDocument();
    expect(screen.queryByText("hub")).not.toBeInTheDocument();

    status.answer(allowed);
    expect(await screen.findByText("hub")).toBeInTheDocument();
    expect(entry()).toBeInTheDocument();
  });

  it.each([
    ["allowed", allowed, household(true)],
    ["blocked", profileBlocked, household(false)],
  ])("keeps the entry while %s checks wait", async (_, status, list) => {
    answer(STATUS, status);
    answer(PROFILES, list);
    answer(MINE, { items: ownRequests });
    mocks.called.mockClear();
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const view = renderHook(({ enabled }) => useRequestsEntryShown({ enabled }), {
      initialProps: { enabled: false },
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      ),
    });
    expect(view.result.current).toBe(true);
    expect(mocks.called).not.toHaveBeenCalled();

    view.rerender({ enabled: true });
    expect(view.result.current).toBe(true);
    await waitFor(() => expect(mocks.called).toHaveBeenCalledWith(STATUS));
    await waitFor(() => expect(client.isFetching()).toBe(0));
    expect(view.result.current).toBe(true);
  });

  it("removes the entry on a denial, also from the next visit", async () => {
    const status = hold(STATUS);
    const visit = load("/requests");
    status.answer(off);
    expect(await screen.findByText("home")).toBeInTheDocument();
    await waitFor(() => expect(entry()).not.toBeInTheDocument());
    visit.unmount();

    hold(STATUS);
    load("/");
    expect(entry()).not.toBeInTheDocument();
  });

  it.each([
    ["opens the page when it allows", allowed, "title page", true],
    ["goes home when it denies", off, "home", false],
  ])("retries a failed check, and %s", async (_, body, page, listed) => {
    const status = hold(STATUS);
    load("/title");
    status.fail();
    const button = await tryAgain();
    expect(entry()).toBeInTheDocument();
    expect(screen.queryByText("title page")).not.toBeInTheDocument();

    const retried = hold(STATUS);
    fireEvent.click(button);
    expect(await screen.findByRole("status")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();
    retried.answer(body);
    expect(await screen.findByText(page)).toBeInTheDocument();
    await waitFor(() => expect(entry() !== null).toBe(listed));
  });

  it.each([
    ["another profile of the account", person(1, "p-2")],
    ["another account", person(2, "p-1")],
    ["an administrator viewing as the account", person(1, "p-1", 9)],
  ])("gives %s nothing of the last person's before the server answers", async (_, next) => {
    const app = load("/title");
    await screen.findByText("title page");
    const stored = { ...localStorage };

    hold(STATUS);
    app.become(next);
    expect(entry()).not.toBeInTheDocument();
    expect(screen.queryByText("title page")).not.toBeInTheDocument();
    expect({ ...localStorage }).toEqual(stored);

    // Nor does the visit take the entry from the person who had it.
    app.become(person(1, "p-1"));
    expect(entry()).toBeInTheDocument();
  });

  it("does not list the entry for another blocked profile's requests", async () => {
    answer(STATUS, profileBlocked);
    answer(PROFILES, household(false));
    answer(MINE, { items: ownRequests });
    const app = load("/requests");
    await screen.findByText("hub");
    await waitFor(() => expect(app.queryClient.isFetching()).toBe(0));
    const stored = { ...localStorage };

    const mine = hold(MINE);
    app.become(person(1, "p-2", undefined, false));
    await waitFor(() => expect(screen.getByText("hub")).toBeInTheDocument());
    expect(entry()).not.toBeInTheDocument();
    mine.answer({ items: [] });
    await waitFor(() => expect(app.queryClient.isFetching()).toBe(0));
    expect(entry()).not.toBeInTheDocument();
    expect({ ...localStorage }).toEqual(stored);
  });

  describe.each(["pending", "failed"])("with the household list %s", (state) => {
    beforeEach(() => {
      const profiles = hold(PROFILES);
      if (state === "failed") profiles.fail();
    });

    it("keeps out a profile blocked since it was chosen", async () => {
      answer(STATUS, profileBlocked);
      const mine = hold(MINE);
      load("/title");
      expect(await screen.findByText("home")).toBeInTheDocument();
      expect(entry()).toBeInTheDocument();
      expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();

      mine.answer({ items: [] });
      await waitFor(() => expect(entry()).not.toBeInTheDocument());
    });

    it.each([
      ["may request", allowed],
      ["belongs to an account that may not", accountRefused],
    ])("lets in a profile unblocked since it was chosen that %s", async (_, body) => {
      mocks.auth = person(1, "p-1", undefined, false);
      answer(STATUS, body);
      load("/title");
      expect(await screen.findByText("title page")).toBeInTheDocument();
      expect(entry()).toBeInTheDocument();
      expect(screen.getByText("search offers requests")).toBeInTheDocument();
    });
  });

  const BLOCKED_HUB = /Requests are turned off for this profile/;
  it.each([
    ["block", "/title", "title page", "home"],
    ["block", "/real-hub", "Discover", BLOCKED_HUB],
    ["unblock", "/real-hub", BLOCKED_HUB, "Discover"],
  ])("follows a new %s on %s before rereading the household list", async (...row) => {
    const [change, path, from, to] = row;
    const blocking = change === "block";
    answer(STATUS, blocking ? allowed : profileBlocked);
    answer(PROFILES, household(blocking));
    answer(MINE, { items: [] });
    const app = load(path);
    await screen.findByText(from);
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success"),
    );

    answer(STATUS, blocking ? profileBlocked : allowed);
    hold(PROFILES);
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    expect(await screen.findByText(to)).toBeInTheDocument();
    expect(screen.queryByText(from)).not.toBeInTheDocument();
  });

  it.each(["a household read", "a profile save"])("honors a block from %s", async (source) => {
    answer(MINE, { items: ownRequests });
    const app = load("/real-hub");
    await screen.findByText("Discover");
    expect(screen.getByText("search offers requests")).toBeInTheDocument();

    const refresh = hold(STATUS);
    const blocked = household(false, "2026-12-28T00:00:00Z");
    if (source === "a profile save") {
      hold(PROFILES);
      answer("PATCH /api/v2/profiles/{id}", blocked.items[0]);
      const { result } = renderHook(useUpdateProfile, {
        wrapper: ({ children }: { children: ReactNode }) => (
          <QueryClientProvider client={app.queryClient}>{children}</QueryClientProvider>
        ),
      });
      await act(async () => {
        await result.current.mutateAsync({ id: "p-1", body: { requests_allowed: false } });
      });
    } else {
      answer(PROFILES, blocked);
      act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    }
    await waitFor(() =>
      expect(
        app.queryClient.getQueryData<{ profiles: Profile[] }>(profileKeys.list())?.profiles[0]
          ?.requests_allowed,
      ).toBe(false),
    );
    refresh.fail();
    await tryAgain();
    expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
    expect(screen.queryByText("Discover")).not.toBeInTheDocument();
    expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();

    if (source === "a household read") {
      answer(PROFILES, household(true, "2027-01-01T00:00:00Z"));
      await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
      expect(screen.queryByText("Discover")).not.toBeInTheDocument();
      expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();
    }

    // A later, successful status read can restore access.
    const confirmed = hold(STATUS);
    fireEvent.click(await tryAgain());
    expect(screen.queryByText("Discover")).not.toBeInTheDocument();
    confirmed.answer(allowed);
    expect(await screen.findByText("Discover")).toBeInTheDocument();
    expect(screen.getByText("search offers requests")).toBeInTheDocument();

    answer(PROFILES, household(false, "2025-01-01T00:00:00Z"));
    await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
    expect(screen.getByText("Discover")).toBeInTheDocument();
    expect(screen.getByText("search offers requests")).toBeInTheDocument();
  });

  it.each([
    ["a later timestamp", "2026-12-28T00:00:01Z"],
    ["the same timestamp", "2026-12-28T00:00:00Z"],
  ])("honors an admin block with %s when refreshes fail", async (_, blockTime) => {
    answer(PROFILES, household(true, "2026-12-28T00:00:00Z"));
    answer(MINE, { items: ownRequests });
    const app = load("/real-hub");
    await screen.findByText("Discover");
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success"),
    );
    await act(() => app.queryClient.refetchQueries({ queryKey: requestKeys.status() }));
    hold(PROFILES).fail();
    hold(STATUS).fail();
    answer(
      "PATCH /api/v2/admin/users/{id}/profiles/{profile_id}",
      household(false, blockTime).items[0],
    );
    const { result } = renderHook(() => useUpdateAdminUserProfile(1), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={app.queryClient}>{children}</QueryClientProvider>
      ),
    });
    act(() => result.current.mutate({ id: "p-1", body: { requests_allowed: false } }));
    await tryAgain();
    expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
    expect(screen.queryByText("Discover")).not.toBeInTheDocument();
    expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();
  });

  it.each([
    ["different profile IDs", "p-2"],
    ["matching profile IDs", "p-1"],
  ])("keeps an admin edit for another household isolated with %s", async (_, profileId) => {
    const app = load("/real-hub");
    await screen.findByText("Discover");
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success"),
    );
    hold(PROFILES).fail();
    hold(STATUS).fail();
    const blocked = household(false, "2026-12-28T00:00:00Z").items[0];
    answer("PATCH /api/v2/admin/users/{id}/profiles/{profile_id}", { ...blocked, id: profileId });
    const { result } = renderHook(() => useUpdateAdminUserProfile(2), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <QueryClientProvider client={app.queryClient}>{children}</QueryClientProvider>
      ),
    });
    act(() => result.current.mutate({ id: profileId, body: { requests_allowed: false } }));
    await waitFor(() => {
      const status = app.queryClient.getQueryCache().findAll({ queryKey: requestKeys.status() })[0];
      expect(status?.state.status).toBe("error");
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("error");
    });
    const householdCache = app.queryClient.getQueryData<{ profiles: Profile[] }>(
      profileKeys.list(),
    );
    expect(householdCache?.profiles).toEqual([
      expect.objectContaining({ id: "p-1", requests_allowed: true }),
    ]);
    expect(screen.getByText("Discover")).toBeInTheDocument();
  });

  it("keeps the current household read when an earlier admin save settles", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const save = "PATCH /api/v2/admin/users/{id}/profiles/{profile_id}";
    const previousSave = hold(save);
    const mutation = renderHook(() => useUpdateAdminUserProfile(1), { wrapper });
    act(() => mutation.result.current.mutate({ id: "p-1", body: { requests_allowed: false } }));
    await waitFor(() => expect(mocks.called).toHaveBeenCalledWith(save));

    setAccessToken("synthetic-next-account");
    setProfileId("p-2");
    mutation.rerender();
    const currentRead = hold(PROFILES);
    const profiles = renderHook(useProfiles, { wrapper });
    await waitFor(() => expect(profiles.result.current.fetchStatus).toBe("fetching"));
    hold(PROFILES).fail();
    await act(async () => previousSave.fail());
    await waitFor(() => expect(mutation.result.current.isError).toBe(true));
    await act(async () => currentRead.answer(household(true, undefined, { id: "p-2" })));
    await waitFor(() =>
      expect(profiles.result.current.data).toEqual([expect.objectContaining({ id: "p-2" })]),
    );
  });

  it("keeps the active household unchanged when an earlier profile save completes", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const save = "PATCH /api/v2/profiles/{id}";
    const previousSave = hold(save);
    const mutation = renderHook(useUpdateProfile, { wrapper });
    act(() => mutation.result.current.mutate({ id: "p-1", body: { requests_allowed: false } }));
    await waitFor(() => expect(mocks.called).toHaveBeenCalledWith(save));

    setAccessToken("synthetic-next-account");
    setProfileId("p-2");
    mutation.rerender();
    answer(PROFILES, household(true, undefined, { id: "p-2" }));
    const profiles = renderHook(useProfiles, { wrapper });
    await waitFor(() => expect(profiles.result.current.isSuccess).toBe(true));
    hold(PROFILES).fail();
    await act(async () => previousSave.answer(household(false).items[0]));
    await waitFor(() => expect(mutation.result.current.isSuccess).toBe(true));
    expect(profiles.result.current.data).toEqual([expect.objectContaining({ id: "p-2" })]);
  });

  it.each([
    ["without a household observer", false, "p-1"],
    ["after a household refresh fails", true, "p-1"],
    ["for different profiles", false, "p-2"],
  ])("keeps overlapping profile saves in order %s", async (_, observed, newerId) => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    if (observed) {
      const profiles = renderHook(useProfiles, { wrapper });
      await waitFor(() => expect(profiles.result.current.isSuccess).toBe(true));
      hold(PROFILES).fail();
    }
    const operation = "PATCH /api/v2/profiles/{id}";
    const saves = () => mocks.called.mock.calls.filter(([name]) => name === operation).length;
    const mutation = renderHook(useUpdateProfile, { wrapper });
    const older = hold(operation);
    act(() => mutation.result.current.mutate({ id: "p-1", body: { requests_allowed: false } }));
    await waitFor(() => expect(saves()).toBe(1));
    const newer = hold(operation);
    act(() =>
      mutation.result.current.mutate({
        id: newerId,
        body: { name: "Newer name", requests_allowed: true },
      }),
    );
    await waitFor(() => expect(saves()).toBe(2));

    const time = "2026-12-28T00:00:00Z";
    await act(async () => {
      newer.answer(household(true, time, { id: newerId, name: "Newer name" }).items[0]);
    });
    await waitFor(() => expect(client.isMutating()).toBe(1));
    await act(async () => older.answer(household(false, time, { name: "Older name" }).items[0]));
    await waitFor(() => expect(client.isMutating()).toBe(0));

    const cached = client.getQueryData<{ profiles: Profile[] }>(profileKeys.list())?.profiles;
    expect(cached?.find((profile) => profile.id === newerId)).toMatchObject({
      name: "Newer name",
      requests_allowed: true,
    });
    if (newerId !== "p-1") {
      expect(cached?.find((profile) => profile.id === "p-1")).toMatchObject({
        name: "Older name",
        requests_allowed: false,
      });
    }
  });

  it("breaks profile save ties within the accepted server revision", async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const profiles = renderHook(useProfiles, { wrapper });
    await waitFor(() => expect(profiles.result.current.isSuccess).toBe(true));
    hold(PROFILES).fail();

    const operation = "PATCH /api/v2/profiles/{id}";
    const mutation = renderHook(useUpdateProfile, { wrapper });
    async function startSave(name: string, allowed: boolean, count: number) {
      const response = hold(operation);
      act(() =>
        mutation.result.current.mutate({ id: "p-1", body: { name, requests_allowed: allowed } }),
      );
      await waitFor(() => {
        const calls = mocks.called.mock.calls.filter(([value]) => value === operation);
        expect(calls).toHaveLength(count);
      });
      return response;
    }
    const first = await startSave("First save", true, 1);
    const second = await startSave("Second save", false, 2);
    const third = await startSave("Third save", true, 3);
    await act(async () => {
      third.answer(household(true, "2026-12-28T00:00:00Z", { name: "Third save" }).items[0]);
    });
    await waitFor(() => expect(client.isMutating()).toBe(2));
    await act(async () => {
      first.answer(household(true, "2026-12-28T00:00:01Z", { name: "First save" }).items[0]);
    });
    await waitFor(() => expect(client.isMutating()).toBe(1));
    expect(profiles.result.current.data[0]?.name).toBe("First save");
    await act(async () => {
      second.answer(household(false, "2026-12-28T00:00:01Z", { name: "Second save" }).items[0]);
    });
    await waitFor(() => expect(client.isMutating()).toBe(0));
    expect(profiles.result.current.data[0]).toMatchObject({
      name: "Second save",
      requests_allowed: false,
    });
  });

  it.each([
    ["the same session", false],
    ["a replacement session", true],
  ])("scopes a request settings save to %s", async (_, replaced) => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const wrapper = ({ children }: { children: ReactNode }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    );
    const settings: RequestSettings = {
      etag: '"initial-settings"',
      requests_enabled: false,
      global_max_requests: 10,
      global_window_days: 30,
      global_auto_approval_enabled: false,
      force_dual_quality: false,
      updated_at: "",
    };
    const operation = "PUT /api/v2/admin/request-settings";
    const save = hold(operation);
    const mutation = renderHook(useUpdateRequestSettings, { wrapper });
    act(() => mutation.result.current.mutate(settings));
    await waitFor(() => expect(mocks.called).toHaveBeenCalledWith(operation));

    if (replaced) {
      setAccessToken("synthetic-next-account");
      setProfileId("p-2");
      mocks.auth = person(2, "p-2");
      mutation.rerender();
    }
    const readsBefore = mocks.statusReads;
    const pending = hold(STATUS);
    const status = renderHook(useRequestFeatureStatus, { wrapper });
    await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 1));

    const refresh = hold(STATUS);
    if (replaced) refresh.fail();
    await act(async () => save.answer(settings));
    await waitFor(() => expect(mutation.result.current.isSuccess).toBe(true));
    await act(async () => pending.answer(allowed));
    if (replaced) {
      await waitFor(() => expect(status.result.current.data?.requests_enabled).toBe(true));
      expect(client.getQueryData(adminKeys.requestSettings())).toBeUndefined();
      expect(mocks.statusReads).toBe(readsBefore + 1);
    } else {
      await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 2));
      expect(client.getQueryData(adminKeys.requestSettings())).toMatchObject({
        requests_enabled: false,
      });
      await act(async () => refresh.answer(off));
      await waitFor(() => expect(status.result.current.data?.requests_enabled).toBe(false));
    }
  });

  it.each([
    ["the same session", false],
    ["a replacement session", true],
  ])("scopes a profile editor completion to %s", async (_, replaced) => {
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const onSaveSuccess = vi.fn();
    const onOpenChange = vi.fn();
    const operation = "PATCH /api/v2/profiles/{id}";
    const save = hold(operation);
    render(
      <QueryClientProvider client={client}>
        <ProfileEditorDialog
          open
          profile={person(1, "p-1").profile}
          libraries={[]}
          onSaveSuccess={onSaveSuccess}
          onOpenChange={onOpenChange}
        />
      </QueryClientProvider>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(mocks.called).toHaveBeenCalledWith(operation));

    if (replaced) setAccessToken("synthetic-next-account");
    await act(async () => save.answer(household(true).items[0]));
    await waitFor(() => expect(client.isMutating()).toBe(0));
    if (replaced) {
      expect(onSaveSuccess).not.toHaveBeenCalled();
      expect(onOpenChange).not.toHaveBeenCalledWith(false);
    } else {
      expect(onSaveSuccess).toHaveBeenCalledWith(expect.objectContaining({ id: "p-1" }), {
        mode: "edit",
        pin: "",
      });
      expect(onOpenChange).toHaveBeenCalledWith(false);
    }
  });

  it("ignores an initial household response that predates an unblock", async () => {
    mocks.auth = person(1, "p-1", undefined, false);
    const beforeUnblock = hold(PROFILES);
    answer(STATUS, profileBlocked);
    answer(MINE, { items: [] });
    const app = load("/real-hub");
    await screen.findByText(BLOCKED_HUB);
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.fetchStatus).toBe("fetching"),
    );

    const afterUnblock = hold(PROFILES);
    answer(STATUS, allowed);
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    await screen.findByText("Discover");

    await act(async () => beforeUnblock.answer(household(false, "2026-12-28T00:00:00Z")));
    expect(app.queryClient.getQueryData(profileKeys.list())).toBeUndefined();
    expect(screen.getByText("Discover")).toBeInTheDocument();
    expect(screen.getByText("search offers requests")).toBeInTheDocument();
    await act(async () => afterUnblock.answer(household(true, "2026-12-28T00:00:01Z")));
    expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success");
  });

  it("rechecks a late household unblock after status confirms a block", async () => {
    const householdRead = hold(PROFILES);
    answer(STATUS, profileBlocked);
    answer(MINE, { items: ownRequests });
    const app = load("/real-hub");
    await screen.findByText(BLOCKED_HUB);
    expect(app.queryClient.getQueryState(profileKeys.list())?.fetchStatus).toBe("fetching");
    const readsBefore = mocks.statusReads;
    const confirmation = hold(STATUS);
    await act(async () => householdRead.answer(household(true, "2026-12-28T00:00:00Z")));
    await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 1));
    expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
    expect(screen.queryByText("Discover")).not.toBeInTheDocument();
    await act(async () => confirmation.answer(allowed));
    expect(await screen.findByText("Discover")).toBeInTheDocument();
    await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
    expect(mocks.statusReads).toBe(readsBefore + 1);
  });

  it.each([
    ["status started first", true],
    ["the household read started first", false],
  ])("reconciles an unblock during paired reads when %s", async (_, statusFirst) => {
    answer(PROFILES, household(false, "2026-12-28T00:00:00Z"));
    answer(STATUS, profileBlocked);
    answer(MINE, { items: ownRequests });
    const app = load("/real-hub");
    await screen.findByText(BLOCKED_HUB);
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success"),
    );

    const readsBefore = mocks.statusReads;
    const blockedStatus = hold(STATUS);
    const householdRead = hold(PROFILES);
    const refreshStatus = () =>
      app.queryClient.invalidateQueries({ queryKey: requestKeys.status() });
    const refreshHousehold = () =>
      app.queryClient.invalidateQueries({ queryKey: profileKeys.list() });
    act(() => {
      if (statusFirst) {
        void refreshStatus();
        void refreshHousehold();
      } else {
        void refreshHousehold();
        void refreshStatus();
      }
    });
    await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 1));
    await act(async () => householdRead.answer(household(true, "2026-12-28T00:00:01Z")));
    expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();

    const fresh = hold(STATUS);
    await act(async () => blockedStatus.answer(profileBlocked));
    if (statusFirst) {
      await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 2));
      expect(screen.queryByText("Discover")).not.toBeInTheDocument();
      await act(async () => fresh.answer(allowed));
      expect(await screen.findByText("Discover")).toBeInTheDocument();
      expect(screen.getByText("search offers requests")).toBeInTheDocument();
    } else {
      expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
    }
    await act(refreshHousehold);
    expect(mocks.statusReads).toBe(readsBefore + (statusFirst ? 2 : 1));
  });

  it.each([
    ["confirms the block", profileBlocked],
    ["confirms access", allowed],
    ["fails", undefined],
  ])("rechecks a late conflicting household block once when status %s", async (_, result) => {
    const householdRead = hold(PROFILES);
    answer(STATUS, allowed);
    answer(MINE, { items: ownRequests });
    const app = load("/real-hub");
    await screen.findByText("Discover");
    expect(app.queryClient.getQueryState(profileKeys.list())?.fetchStatus).toBe("fetching");

    const readsBefore = mocks.statusReads;
    const confirmation = hold(STATUS);
    const blocked = household(false, "2026-12-28T00:00:00Z");
    await act(async () => householdRead.answer(blocked));
    await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 1));
    expect(screen.getByText("Discover")).toBeInTheDocument();

    await act(async () => {
      if (result) confirmation.answer(result);
      else confirmation.fail();
    });
    if (result === profileBlocked) {
      expect(await screen.findByText(BLOCKED_HUB)).toBeInTheDocument();
      expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();
    } else {
      expect(screen.getByText("Discover")).toBeInTheDocument();
      expect(screen.getByText("search offers requests")).toBeInTheDocument();
    }

    await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
    expect(mocks.statusReads).toBe(readsBefore + 1);
  });

  it.each([
    ["the old block", "2026-12-28T00:00:00Z", undefined, false],
    ["a newer block", "2026-12-28T00:00:01Z", undefined, true],
    ["a changed block with the same timestamp", "2026-12-28T00:00:00Z", { name: "Renamed" }, true],
  ])(
    "reconciles %s after an access retry overtakes the initial household read",
    async (_, blockTime, fields, isNewBlock) => {
      const beforeUnblock = hold(PROFILES);
      hold(STATUS).fail();
      answer(MINE, { items: [] });
      const app = load("/real-hub");
      const retry = await tryAgain();
      expect(app.queryClient.getQueryState(profileKeys.list())?.fetchStatus).toBe("fetching");

      answer(STATUS, allowed);
      fireEvent.click(retry);
      await screen.findByText("Discover");

      await act(async () => beforeUnblock.answer(household(false, "2026-12-28T00:00:00Z")));
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success");
      expect(screen.getByText("Discover")).toBeInTheDocument();
      expect(screen.getByText("search offers requests")).toBeInTheDocument();

      answer(PROFILES, household(false, blockTime, fields));
      hold(STATUS).fail();
      act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
      await waitFor(() => {
        expect(app.queryClient.getQueryState(profileKeys.list())?.fetchStatus).toBe("idle");
        const [status] = app.queryClient
          .getQueryCache()
          .findAll({ queryKey: requestKeys.status() });
        expect(status?.state.status).toBe("error");
      });
      if (isNewBlock) {
        await tryAgain();
        expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
        expect(screen.queryByText("Discover")).not.toBeInTheDocument();
        expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();
      } else {
        expect(screen.getByText("Discover")).toBeInTheDocument();
        expect(screen.getByText("search offers requests")).toBeInTheDocument();
      }
    },
  );

  it.each([
    ["a newer timestamp", "2026-12-28T00:00:02Z", undefined],
    ["a changed language and the same timestamp", "2026-12-28T00:00:00Z", { language: "fr" }],
  ])("honors a new block with %s after a missed unblock", async (_, time, fields) => {
    answer(PROFILES, household(false, "2026-12-28T00:00:00Z"));
    answer(STATUS, profileBlocked);
    answer(MINE, { items: ownRequests });
    const app = load("/real-hub");
    await screen.findByText(BLOCKED_HUB);
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success"),
    );

    hold(PROFILES).fail();
    answer(STATUS, allowed);
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    await screen.findByText("Discover");
    expect(screen.getByText("search offers requests")).toBeInTheDocument();
    await waitFor(() =>
      expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("error"),
    );

    answer(PROFILES, household(false, time, fields));
    hold(STATUS).fail();
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    await tryAgain();
    expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
    expect(screen.queryByText("Discover")).not.toBeInTheDocument();
    expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();
  });

  it.each(["complete", "failed", "incomplete"])(
    "keeps confirmed history when a refresh is %s while waiting for unblock status",
    async (history) => {
      const own = ownRequests[0];
      if (!own) throw new Error("Expected an active profile request in the fixture");
      const foreign = {
        ...own,
        id: "foreign",
        title: "Other profile",
        requested_by_profile_id: "p-2",
      };
      answer(MINE, { items: [...ownRequests, foreign] });
      const app = load("/real-hub");
      await screen.findByText("Discover");

      answer(PROFILES, household(false, "2026-12-28T00:00:00Z"));
      hold(STATUS).fail();
      act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
      await tryAgain();
      expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
      await screen.findAllByText(own.title);

      answer(PROFILES, household(true, "2026-12-28T00:00:01Z"));
      if (history === "failed") hold(MINE).fail();
      if (history === "incomplete") {
        answer(MINE, {
          items: [{ ...own, title: "Unconfirmed history" }, foreign],
          page: { has_more: true },
        });
      }
      const unblockStatus = hold(STATUS);
      const readsBeforeUnblock = mocks.statusReads;
      act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
      await waitFor(() => {
        const profiles = app.queryClient.getQueryData<{ profiles: Profile[] }>(profileKeys.list());
        expect(profiles?.profiles[0]?.requests_allowed).toBe(true);
      });
      await act(async () => unblockStatus.fail());
      const retry = await tryAgain();
      expect(mocks.statusReads).toBe(readsBeforeUnblock + 1);
      const retryHistory =
        history === "complete" ? null : await screen.findByRole("button", { name: "Retry" });
      expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
      expect(screen.getAllByText(own.title).length).toBeGreaterThan(0);
      expect(screen.queryByText("Other profile")).not.toBeInTheDocument();
      expect(screen.queryByText("Unconfirmed history")).not.toBeInTheDocument();
      expect(screen.queryByText("Discover")).not.toBeInTheDocument();
      expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();

      if (retryHistory) {
        answer(MINE, { items: [{ ...own, title: "Confirmed history" }, foreign] });
        fireEvent.click(retryHistory);
        await screen.findByText("Confirmed history");
        expect(screen.queryByText("Other profile")).not.toBeInTheDocument();
      }

      answer(STATUS, allowed);
      fireEvent.click(retry);
      expect(await screen.findByText("Discover")).toBeInTheDocument();
      expect(screen.getByText("search offers requests")).toBeInTheDocument();
    },
  );

  it.each(["still blocked", "offline"])(
    "checks a household-only unblock once when status is %s",
    async (status) => {
      answer(PROFILES, household(false, "2026-12-28T00:00:00Z"));
      answer(STATUS, profileBlocked);
      answer(MINE, { items: ownRequests });
      const app = load("/real-hub");
      await screen.findByText(BLOCKED_HUB);
      await waitFor(() =>
        expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe("success"),
      );
      const readsBefore = mocks.statusReads;
      const pending = hold(STATUS);
      answer(PROFILES, household(true, "2026-12-28T00:00:00Z"));
      await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
      await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 1));
      expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
      expect(screen.queryByText("Discover")).not.toBeInTheDocument();
      if (status === "offline") await act(async () => pending.fail());
      else await act(async () => pending.answer(profileBlocked));

      await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
      expect(mocks.statusReads).toBe(readsBefore + 1);
      expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
      expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();
      answer(STATUS, allowed);
      if (status === "offline") fireEvent.click(await tryAgain());
      else await act(() => app.queryClient.refetchQueries({ queryKey: requestKeys.status() }));
      expect(await screen.findByText("Discover")).toBeInTheDocument();
    },
  );

  it.each(["allowed", "missing"])(
    "checks a household unblock when status confirmed a block and the prior record was %s",
    async (priorRecord) => {
      const priorHousehold = household(true, "2026-12-28T00:00:00Z");
      if (priorRecord === "allowed") answer(PROFILES, priorHousehold);
      else hold(PROFILES).fail();
      answer(STATUS, profileBlocked);
      answer(MINE, { items: ownRequests });
      const app = load("/real-hub");
      await screen.findByText(BLOCKED_HUB);
      await waitFor(() =>
        expect(app.queryClient.getQueryState(profileKeys.list())?.status).toBe(
          priorRecord === "allowed" ? "success" : "error",
        ),
      );
      const readsBefore = mocks.statusReads;
      const confirmation = hold(STATUS);
      if (priorRecord === "allowed") {
        await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
        expect(mocks.statusReads).toBe(readsBefore);
      }

      answer(PROFILES, household(true, "2026-12-28T00:00:01Z"));
      await act(() => app.queryClient.invalidateQueries({ queryKey: profileKeys.list() }));
      await waitFor(() => expect(mocks.statusReads).toBe(readsBefore + 1));
      expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();
      expect(screen.queryByText("Discover")).not.toBeInTheDocument();
      expect(screen.queryByText("search offers requests")).not.toBeInTheDocument();

      await act(async () => confirmation.answer(allowed));
      expect(await screen.findByText("Discover")).toBeInTheDocument();
      expect(screen.getByText("search offers requests")).toBeInTheDocument();
      expect(mocks.statusReads).toBe(readsBefore + 1);
    },
  );

  it("retains confirmed access after an unrelated profile edit", async () => {
    answer(MINE, { items: [] });
    const app = load("/real-hub");
    await screen.findByText("Discover");
    const profileVersion = "2026-12-28T00:00:00Z";
    answer(PROFILES, household(true, profileVersion));
    hold(STATUS).fail();
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    await waitFor(() => {
      const profiles = app.queryClient.getQueryData<{ profiles: Profile[] }>(profileKeys.list());
      const status = app.queryClient.getQueryCache().findAll({ queryKey: requestKeys.status() })[0];
      expect(profiles?.profiles[0]?.updated_at).toBe(profileVersion);
      expect(status?.state.status).toBe("error");
    });
    expect(screen.getByText("Discover")).toBeInTheDocument();
    expect(screen.getByText("search offers requests")).toBeInTheDocument();
  });

  it.each([
    ["the cap is reached", 4, true],
    ["the cursor is missing", 1, false],
  ])("offers a list retry for partial history when %s", async (_, pageLimit, hasCursor) => {
    answer(STATUS, profileBlocked);
    const own = ownRequests[0];
    if (!own) throw new Error("Expected an active profile request in the fixture");
    const minePage = vi.fn((cursor?: string) => {
      const page = Number(cursor ?? 0);
      return {
        items: page === 0 ? [own] : [],
        page: { has_more: true, next_cursor: hasCursor ? String(page + 1) : undefined },
      };
    });
    mocks.minePage = minePage;
    const app = load("/real-hub");
    const retry = await screen.findByRole("button", { name: "Retry" });
    expect(minePage).toHaveBeenCalledTimes(pageLimit);
    expect(entry()).toBeInTheDocument();
    const { user, profile } = person(1, "p-1");
    expect(requestsEntryHint.get(personId(user, profile))).toBe(true);
    const active = { queryKey: requestKeys.mineAll(), type: "active" } as const;
    expect(app.queryClient.getQueryCache().findAll(active)[0]?.state.data).toBeUndefined();

    mocks.minePage = () => ({ items: [own] });
    fireEvent.click(retry);
    expect(await screen.findByText(own.title)).toBeInTheDocument();
    expect(entry()).toBeInTheDocument();
  });

  it.each([
    ["the list ends", false],
    ["the requested quota is reached", true],
  ])("returns the matching history when %s", async (_, hasMore) => {
    const own = ownRequests[0];
    if (!own) throw new Error("Expected an active profile request in the fixture");
    mocks.minePage = () => ({ items: [own], page: { has_more: hasMore } });
    const rows = await listMyMediaRequestsV2({ limit: hasMore ? 1 : 2 }, { profileId: "p-1" });
    expect(rows).toEqual([expect.objectContaining({ id: own.id })]);
  });

  it.each([
    ["reaches the cap with an own match", true, false],
    ["reaches the cap with other matches", false, false],
    ["fails after an own match", true, true],
    ["fails after other matches", false, true],
  ])("handles an incomplete first history scan that %s", async (_, foundOwn, pageFails) => {
    answer(STATUS, profileBlocked);
    const { user, profile } = person(1, "p-1");
    const personKey = personId(user, profile);
    requestsEntryHint.set(personKey, false);
    const own = ownRequests[0];
    if (!own) throw new Error("Expected an active profile request in the fixture");
    const foreign = {
      ...own,
      id: "foreign",
      title: "Other profile",
      requested_by_profile_id: "p-2",
    };
    const minePage = vi.fn((cursor?: string) => {
      const page = Number(cursor ?? 0);
      if (pageFails && page === 1) throw new Error("Offline");
      return {
        items: foundOwn && page === (pageFails ? 0 : 2) ? [foreign, own] : [foreign],
        page: { has_more: true, next_cursor: String(page + 1) },
      };
    });
    mocks.minePage = minePage;
    const app = load("/");
    const active = { queryKey: requestKeys.mineAll(), type: "active" } as const;
    const history = () => app.queryClient.getQueryCache().findAll(active)[0]?.state;
    await waitFor(() => expect(history()?.status).toBe("error"));
    expect(history()?.data).toBeUndefined();
    expect(minePage).toHaveBeenCalledTimes(pageFails ? 2 : 4);

    if (!foundOwn) {
      expect(entry()).not.toBeInTheDocument();
      expect(requestsEntryHint.get(personKey)).toBe(false);
      return;
    }

    fireEvent.click(await screen.findByRole("link", { name: "Requests entry" }));
    const retry = await screen.findByRole("button", { name: "Retry" });
    expect(screen.queryByText(own.title)).not.toBeInTheDocument();
    expect(screen.queryByText(foreign.title)).not.toBeInTheDocument();
    expect(requestsEntryHint.get(personKey)).toBe(true);

    mocks.minePage = () => ({ items: [own, foreign] });
    fireEvent.click(retry);
    expect(await screen.findByText(own.title)).toBeInTheDocument();
    expect(screen.queryByText(foreign.title)).not.toBeInTheDocument();
  });

  it("preserves cancellation after finding an own request on the previous page", async () => {
    const controller = new AbortController();
    const abort = new DOMException("Cancelled", "AbortError");
    mocks.minePage = (cursor) => {
      if (cursor) {
        controller.abort(abort);
        throw abort;
      }
      return { items: ownRequests, page: { has_more: true, next_cursor: "next" } };
    };
    await expect(
      listMyMediaRequestsV2({ limit: 100 }, { profileId: "p-1", signal: controller.signal }),
    ).rejects.toBe(abort);
  });

  it.each([
    ["401", historyPageProblem(401), 2],
    ["403", historyPageProblem(403), 2],
    ["404", historyPageProblem(404), 2],
    ["a timeout", new V2TimeoutError(MINE, 30_000), 2],
    ["503", historyPageProblem(503), 4],
  ])("preserves the production history retry policy after %s", async (_, failure, calls) => {
    answer(STATUS, profileBlocked);
    const { user, profile } = person(1, "p-1");
    const personKey = personId(user, profile);
    requestsEntryHint.set(personKey, false);
    const minePage = vi.fn((cursor?: string) => {
      if (cursor) throw failure;
      return { items: ownRequests, page: { has_more: true, next_cursor: "next" } };
    });
    mocks.minePage = minePage;
    const defaults = productionQueryClient.getDefaultOptions();
    const client = new QueryClient({
      defaultOptions: { ...defaults, queries: { ...defaults.queries, retryDelay: 0 } },
    });
    load("/", client);
    const active = { queryKey: requestKeys.mineAll(), type: "active" } as const;
    const history = () => client.getQueryCache().findAll(active)[0]?.state;
    await waitFor(() => expect(history()?.status).toBe("error"));
    expect(minePage).toHaveBeenCalledTimes(calls);
    expect(history()?.data).toBeUndefined();
    expect(history()?.error).toMatchObject({ cause: failure });
    expect(await screen.findByRole("link", { name: "Requests entry" })).toBeInTheDocument();
    expect(requestsEntryHint.get(personKey)).toBe(true);
  });

  it("keeps the entry until a blocked profile's own list confirms it is empty", async () => {
    const { user, profile } = person(1, "p-1");
    const personKey = personId(user, profile);
    answer(MINE, { items: [] });
    const app = load("/real-hub");
    const mineQueries = { queryKey: requestKeys.mineAll(), type: "active" } as const;
    const ownList = () => app.queryClient.getQueryCache().findAll(mineQueries)[0]?.state;
    await waitFor(() => expect(ownList()?.data).toEqual([]));
    // Simulate a profile block while the Requests hub has an empty list cached.
    const mine = hold(MINE);
    answer(STATUS, profileBlocked);
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    await screen.findByText(BLOCKED_HUB);
    expect(ownList()?.fetchStatus).toBe("fetching");
    expect(entry()).toBeInTheDocument();

    mine.fail();
    await waitFor(() => expect(ownList()?.status).toBe("error"));
    expect(entry()).toBeInTheDocument();
    expect(requestsEntryHint.get(personKey)).toBe(true);

    answer(MINE, { items: [] });
    fireEvent.click(await screen.findByRole("button", { name: "Retry" }));
    await waitFor(() => expect(entry()).not.toBeInTheDocument());
    expect(requestsEntryHint.get(personKey)).toBe(false);

    const previousRefresh = hold(MINE);
    act(() => void app.queryClient.invalidateQueries(mineQueries));
    await waitFor(() => expect(ownList()?.fetchStatus).toBe("fetching"));

    const refreshAccess = () =>
      app.queryClient.invalidateQueries({ queryKey: requestKeys.statusFor(personKey) });
    answer(MINE, { items: [] });
    answer(STATUS, allowed);
    act(() => void refreshAccess());
    await screen.findByText("Discover");
    expect(entry()).toBeInTheDocument();

    // An earlier block's empty result cannot settle a later block either.
    const nextMine = hold(MINE);
    answer(STATUS, profileBlocked);
    act(() => void refreshAccess());
    await screen.findByText(BLOCKED_HUB);
    expect(ownList()?.fetchStatus).toBe("fetching");
    expect(entry()).toBeInTheDocument();

    previousRefresh.answer({ items: [] });
    nextMine.answer({ items: ownRequests });
    await waitFor(() => expect(ownList()?.data).toHaveLength(ownRequests.length));
    expect(entry()).toBeInTheDocument();
  });

  it("keeps the blocked sidebar and first hub open scoped to the active profile", async () => {
    const [own, other] = ownRequests;
    if (!own || !other) throw new Error("Expected two requests in the fixture");
    const ownRow = { ...own, title: "Active profile request" };
    const otherRow = { ...other, title: "Other profile request", requested_by_profile_id: "p-2" };
    answer(STATUS, profileBlocked);
    answer(PROFILES, household(false));
    answer(MINE, { items: [ownRow] });
    const app = load("/");
    const mine = { queryKey: requestKeys.mineAll(), type: "active" } as const;
    const cache = () => app.queryClient.getQueryCache().findAll(mine)[0]?.state.data;
    await waitFor(() => expect(cache()).toEqual([expect.objectContaining({ id: ownRow.id })]));

    // The list refresh sees the temporary unblock before the status does.
    answer(MINE, { items: [otherRow, ownRow] });
    await act(() => app.queryClient.invalidateQueries(mine));
    expect.soft(cache()).toEqual([expect.objectContaining({ id: ownRow.id })]);

    // The server has reblocked the profile. Its next response is still pending.
    const reblocked = hold(MINE);
    act(() => void app.queryClient.invalidateQueries(mine));
    fireEvent.click(await screen.findByText("Requests entry"));
    expect(await screen.findByText(ownRow.title)).toBeInTheDocument();
    expect(screen.queryByText(otherRow.title)).not.toBeInTheDocument();
    reblocked.answer({ items: [ownRow] });
  });

  it("replaces a pending first access read when policy changes", async () => {
    const oldRead = hold(STATUS);
    const { user, profile } = person(1, "p-1");
    const key = requestKeys.statusFor(personId(user, profile));
    const app = load("/title");
    const status = () => app.queryClient.getQueryState(key);
    await waitFor(() => expect(status()?.fetchStatus).toBe("fetching"));

    const freshRead = hold(STATUS);
    act(() => invalidateAccessDependentState(app.queryClient, { allowDashboardRefetch: true }));
    await act(async () => oldRead.answer(allowed));
    expect(status()?.data).toBeUndefined();
    expect(screen.queryByText("title page")).not.toBeInTheDocument();

    freshRead.answer(profileBlocked);
    expect(await screen.findByText("home")).toBeInTheDocument();
  });

  it.each([
    ["finds an older request", 2, true],
    ["preserves the hint when more pages remain", 4, false],
  ])("%s after the first 100 rows belong to another profile", async (_, otherPages, found) => {
    answer(STATUS, profileBlocked);
    const own = ownRequests[0];
    if (!own) throw new Error("Expected an active profile request in the fixture");
    mocks.minePage = (cursor) => {
      const page = Number(cursor ?? 0);
      if (page === otherPages) return { items: [own] };
      return {
        items: Array.from({ length: 50 }, (_, index) => ({
          ...own,
          id: `p-2-${page}-${index}`,
          requested_by_profile_id: "p-2",
        })),
        page: { has_more: true, next_cursor: String(page + 1) },
      };
    };
    const app = load("/");
    const mine = { queryKey: requestKeys.mineAll(), type: "active" } as const;
    const state = () => app.queryClient.getQueryCache().findAll(mine)[0]?.state;
    await waitFor(() => expect(state()?.fetchStatus).toBe("idle"));
    expect(entry()).toBeInTheDocument();
    const { user, profile } = person(1, "p-1");
    expect(requestsEntryHint.get(personId(user, profile))).toBe(true);
    if (found) {
      expect(state()?.data).toEqual([expect.objectContaining({ id: own.id })]);
    } else {
      expect(state()?.status).toBe("error");
      expect(state()?.data).toBeUndefined();
      mocks.minePage = () => ({ items: [] });
      await act(() => app.queryClient.invalidateQueries(mine));
      await waitFor(() => expect(entry()).not.toBeInTheDocument());
      expect(requestsEntryHint.get(personId(user, profile))).toBe(false);
    }
  });

  it.each([
    ["the hub", "/real-hub", "Discover"],
    ["a title", "/", "title page"],
  ])("offers a retry on %s after the unblock refresh fails", async (_, path, target) => {
    answer(STATUS, profileBlocked);
    answer(PROFILES, household(false));
    answer(MINE, { items: [] });
    const app = load(path);
    const status = { queryKey: requestKeys.status() };
    await waitFor(() =>
      expect(app.queryClient.getQueryCache().findAll(status)[0]?.state.status).toBe("success"),
    );

    answer(PROFILES, household(true));
    const failedRefresh = hold(STATUS);
    act(() => {
      void app.queryClient.invalidateQueries({ queryKey: profileKeys.list() });
      void app.queryClient.invalidateQueries(status);
    });
    await waitFor(() =>
      expect(
        app.queryClient.getQueryData<{ profiles: Profile[] }>(profileKeys.list())?.profiles[0]
          ?.requests_allowed,
      ).toBe(true),
    );
    if (path === "/") {
      fireEvent.click(screen.getByText("Title link"));
      expect(await screen.findByRole("status")).toHaveTextContent("Loading");
    }
    failedRefresh.fail();
    const retry = await tryAgain();
    expect(screen.queryByText(target)).not.toBeInTheDocument();
    if (path === "/real-hub") expect(screen.getByText(BLOCKED_HUB)).toBeInTheDocument();

    const refreshed = hold(STATUS);
    fireEvent.click(retry);
    expect(screen.queryByText(target)).not.toBeInTheDocument();
    refreshed.answer(allowed);
    expect(await screen.findByText(target)).toBeInTheDocument();
  });

  describe.each([
    ["the household manager", useUpdateProfile, "PATCH /api/v2/profiles/{id}"],
    [
      "an administrator",
      () => useUpdateAdminUserProfile(1),
      "PATCH /api/v2/admin/users/{id}/profiles/{profile_id}",
    ],
  ] as const)("when %s saves the active profile", (_, useSave, operation) => {
    it.each([
      ["block", "Discover", BLOCKED_HUB],
      ["unblock", BLOCKED_HUB, "Discover"],
    ])("follows the %s at once", async (change, from, to) => {
      const blocking = change === "block";
      answer(STATUS, blocking ? allowed : profileBlocked);
      answer(PROFILES, household(blocking));
      answer(MINE, { items: [] });
      const app = load("/real-hub");
      await screen.findByText(from);

      answer(STATUS, blocking ? profileBlocked : allowed);
      answer(operation, household(!blocking).items[0]);
      const { result } = renderHook(() => useSave(), {
        wrapper: ({ children }: { children: ReactNode }) => (
          <QueryClientProvider client={app.queryClient}>{children}</QueryClientProvider>
        ),
      });
      act(() => result.current.mutate({ id: "p-1", body: { requests_allowed: !blocking } }));
      expect(await screen.findByText(to)).toBeInTheDocument();
      expect(screen.queryByText(from)).not.toBeInTheDocument();
    });
  });

  it.each([
    ["opens Requests", () => fireEvent.click(screen.getByText("Requests entry"))],
    ["returns to the window", () => window.dispatchEvent(new Event("visibilitychange"))],
  ])("rereads a blocked profile's requests that failed once it %s", async (_, recover) => {
    answer(STATUS, profileBlocked);
    answer(PROFILES, household(false));
    hold(MINE).fail();
    const app = load("/");
    const cache = app.queryClient.getQueryCache();
    await waitFor(() =>
      expect(
        cache.findAll({ queryKey: requestKeys.mineAll(), type: "active" })[0]?.state.status,
      ).toBe("error"),
    );
    expect(entry()).toBeInTheDocument();

    answer(MINE, { items: [] });
    act(() => void recover());
    await waitFor(() => expect(entry()).not.toBeInTheDocument());

    hold(STATUS);
    app.unmount();
    load("/");
    expect(entry()).not.toBeInTheDocument();
  });

  it("lists the entry for a blocked profile that has requests of its own", async () => {
    localStorage.clear();
    answer(STATUS, profileBlocked);
    answer(PROFILES, household(false));
    answer(MINE, { items: ownRequests });
    load("/requests");
    expect(await screen.findByText("Requests entry")).toBeInTheDocument();
    expect(screen.getByText("hub")).toBeInTheDocument();
  });
});
