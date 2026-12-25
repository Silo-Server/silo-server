/**
 * The sidebar's Requests entry and the request pages' guard while the server
 * is still being asked: the entry keeps its place for the person who had it,
 * and nothing behind it mounts before access is confirmed.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router";
import { beforeEach, describe, expect, it, vi } from "vitest";

import listMyRequestsOk from "../../contracts/api/v2/fixtures/list_my_requests_ok.json";
import listProfilesOk from "../../contracts/api/v2/fixtures/list_profiles_ok.json";
import requestStatusOk from "../../contracts/api/v2/fixtures/request_status_ok.json";
import type { Profile, User } from "@/api/types";
import type { useAuth } from "@/hooks/useAuth";

type Person = Pick<ReturnType<typeof useAuth>, "user" | "profile">;

const mocks = vi.hoisted(() => ({
  auth: null as unknown,
  answers: {} as Record<string, Promise<unknown>>,
}));

vi.mock("@/hooks/useAuth", async () => {
  const actual = await vi.importActual<typeof import("@/hooks/useAuth")>("@/hooks/useAuth");
  return { ...actual, useAuth: () => mocks.auth, useOptionalAuth: () => mocks.auth };
});

vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: (operation: string) => mocks.answers[operation] ?? new Promise(() => {}),
}));

import { RequireRequestsEnabled } from "@/App";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useRequestsEntryShown } from "@/hooks/useCanRequest";

const STATUS = "GET /api/v2/requests/status";
const PROFILES = "GET /api/v2/profiles";
const MINE = "GET /api/v2/requests/mine";

const allowed = requestStatusOk;
const refused = { ...allowed, allowed: false };
const off = { ...refused, state: "disabled", requests_enabled: false };
const household = (requestsAllowed: boolean) => ({
  ...listProfilesOk,
  items: [{ ...listProfilesOk.items[0], id: "p-1", requests_allowed: requestsAllowed }],
});

function person(userId: number, profileId: string, impersonatorId?: number): Person {
  return {
    user: {
      id: userId,
      impersonation: impersonatorId && { active: true, impersonator_user_id: impersonatorId },
    } as User,
    // As saved when the profile was chosen, before any block.
    profile: { id: profileId, name: profileId, requests_allowed: true } as Profile,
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
  return { answer: answerHeld, fail: () => fail(new Error("offline")) };
}

function Entry() {
  const shown = useRequestsEntryShown();
  const answered = useRequestFeatureStatus().data !== undefined;
  return (
    <>
      {shown && <a href="/requests">Requests entry</a>}
      {answered && <p>status answered</p>}
    </>
  );
}

/** A page load: nothing cached, only what this browser stored. */
function load(path: string) {
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const tree = () => (
    <QueryClientProvider client={queryClient}>
      <MemoryRouter initialEntries={[path]}>
        <Entry />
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
    /** Changes the person in place, as choosing a profile or signing in does. */
    become: (next: Person) => {
      mocks.auth = next;
      queryClient.clear();
      view.rerender(tree());
    },
  };
}

const entry = () => screen.queryByText("Requests entry");

describe("Requests while access is checked", () => {
  beforeEach(async () => {
    localStorage.clear();
    sessionStorage.clear();
    // The person was here before, with requests available.
    mocks.auth = person(1, "p-1");
    mocks.answers = {};
    answer(STATUS, allowed);
    answer(PROFILES, household(true));
    const visit = load("/");
    await screen.findByText("Requests entry");
    visit.unmount();
  });

  it("keeps the entry in place, and opens the page only once access is confirmed", async () => {
    const status = hold(STATUS);
    load("/requests");
    expect(entry()).toBeInTheDocument();
    expect(screen.queryByText("hub")).not.toBeInTheDocument();

    status.answer(allowed);
    expect(await screen.findByText("hub")).toBeInTheDocument();
    expect(entry()).toBeInTheDocument();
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

  it("keeps the entry and offers a retry when the check fails", async () => {
    const status = hold(STATUS);
    load("/requests");
    status.fail();
    expect(await screen.findByRole("button", { name: "Try again" })).toBeInTheDocument();
    expect(entry()).toBeInTheDocument();
  });

  it.each([
    ["another profile of the account", person(1, "p-2")],
    ["another account", person(2, "p-1")],
    ["an administrator viewing as the account", person(1, "p-1", 9)],
  ])("gives %s no entry before the server answers", async (_, next) => {
    const app = load("/");
    await screen.findByText("Requests entry");

    hold(STATUS);
    app.become(next);
    expect(entry()).not.toBeInTheDocument();

    // Nor does the visit take the entry from the person who had it.
    app.become(person(1, "p-1"));
    expect(entry()).toBeInTheDocument();
  });

  it("waits for the household list before trusting a profile saved before its block", async () => {
    answer(STATUS, refused);
    const profiles = hold(PROFILES);
    const mine = hold(MINE);
    load("/title");
    await screen.findByText("status answered");
    expect(screen.queryByText("title page")).not.toBeInTheDocument();
    expect(entry()).toBeInTheDocument();

    profiles.answer(household(false));
    expect(await screen.findByText("home")).toBeInTheDocument();
    expect(entry()).toBeInTheDocument();

    mine.answer({ items: [] });
    await waitFor(() => expect(entry()).not.toBeInTheDocument());
  });

  it("lists the entry for a blocked profile that has requests of its own", async () => {
    localStorage.clear();
    answer(STATUS, refused);
    answer(PROFILES, household(false));
    answer(MINE, { items: listMyRequestsOk.items });
    load("/requests");
    expect(await screen.findByText("Requests entry")).toBeInTheDocument();
    expect(screen.getByText("hub")).toBeInTheDocument();
  });
});
