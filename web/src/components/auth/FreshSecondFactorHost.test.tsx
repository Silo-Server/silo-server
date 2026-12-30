// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  captureProfileRequestContext,
  setAccessToken,
  setProfileId,
  setRefreshToken,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import { secondFactorKeys } from "@/hooks/queries/secondFactor";
import { FreshSecondFactorHost } from "./FreshSecondFactorHost";

const auth = vi.hoisted(() => ({ user: { id: 1 } as { id: number } | null }));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => auth }));

const CHANGE = "/api/v2/api-keys";
const VERIFY = "/api/v2/account/second-factor/verify";
const sent: Array<{ url: string; body: unknown; token: string | undefined }> = [];
let fresh: boolean;
let verify: () => Response | Promise<Response>;

const problem = (status: number, id: string, members = {}) =>
  new Response(
    JSON.stringify({
      type: `https://siloserver.org/docs/api/v2/problems/${id}`,
      title: id,
      status,
      ...members,
    }),
    { status, headers: { "Content-Type": "application/problem+json" } },
  );
const ok = (body: unknown) =>
  new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
const to = (url: string) => sent.filter((request) => request.url === url);

// Any operation will do: the refusal is handled where every request passes.
const change = (options: { signal?: AbortSignal; bound?: boolean } = {}) =>
  v2("POST /api/v2/api-keys", {
    body: { label: "Backup", scopes: [] },
    signal: options.signal,
    ...(options.bound ? { profileContext: captureProfileRequestContext()! } : {}),
  });

let client: QueryClient;
const host = () => (
  <QueryClientProvider client={client}>
    <FreshSecondFactorHost />
  </QueryClientProvider>
);
const mount = () => render(host());

beforeEach(() => {
  client = new QueryClient();
  sent.length = 0;
  fresh = false;
  auth.user = { id: 1 };
  setAccessToken("token-1");
  setRefreshToken(null);
  setProfileId("p-main");
  verify = () => {
    fresh = true;
    return ok({ second_factor_at: "x", fresh_until: "y" });
  };
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init: RequestInit) => {
      sent.push({
        url: String(url),
        body: JSON.parse(String(init.body)),
        token: new Headers(init.headers).get("Authorization") ?? undefined,
      });
      if (String(url) === "/api/v2/auth/refresh") {
        return ok({ access_token: "token-2", refresh_token: "refresh-2", expires_in: 3600 });
      }
      if (String(url) === VERIFY) return verify();
      return fresh
        ? ok({ id: "1" })
        : problem(403, "recent_second_factor_required", {
            second_factor: { methods: ["totp", "recovery_code"] },
          });
    }),
  );
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

async function enter(code = "123456") {
  const field = await screen.findByLabelText("6-digit code", {}, { timeout: 5000 });
  fireEvent.change(field, { target: { value: code } });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
}

it("asks for a code and then repeats the same change once", async () => {
  mount();
  const result = change();
  await enter();
  await expect(result).resolves.toEqual({ id: "1" });
  expect(to(VERIFY).map((request) => request.body)).toEqual([{ method: "totp", code: "123456" }]);
  expect(to(CHANGE).map((request) => request.body)).toEqual([
    { label: "Backup", scopes: [] },
    { label: "Backup", scopes: [] },
  ]);
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
});

it("has the account's two-step state read again, which a recovery code changes", async () => {
  client.setQueryData(secondFactorKeys.account, { recovery_codes_remaining: 1 });
  mount();
  const result = change();
  await enter();
  await result;
  expect(client.getQueryState(secondFactorKeys.account)?.isInvalidated).toBe(true);
});

it("doesn't ask again when the repeated change is refused too", async () => {
  mount();
  verify = () => ok({ second_factor_at: "x", fresh_until: "y" });
  const result = change();
  const refused = expect(result).rejects.toMatchObject({
    problemType: "recent_second_factor_required",
  });
  await enter();
  await refused;
  expect(to(CHANGE)).toHaveLength(2);
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
});

it("goes on without a code when two-step sign-in was turned off meanwhile", async () => {
  mount();
  verify = () => {
    fresh = true;
    return problem(409, "conflict");
  };
  const result = change();
  await enter();
  await expect(result).resolves.toEqual({ id: "1" });
  expect(to(CHANGE)).toHaveLength(2);
});

it("leaves a refusal no code can lift alone", async () => {
  mount();
  vi.mocked(fetch).mockImplementation(async () => problem(403, "permission_denied"));
  await expect(change()).rejects.toMatchObject({ problemType: "permission_denied" });
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("keeps the dialog open for a wrong code", async () => {
  mount();
  verify = () => problem(422, "validation_failed", { errors: [{ location: "body.code" }] });
  const result = change();
  result.catch(() => {});
  await enter();
  expect(await screen.findByRole("alert")).toHaveTextContent("That code didn’t work.");
  expect(to(CHANGE)).toHaveLength(1);
});

it("changes nothing and says so when the dialog is closed, even mid-check", async () => {
  mount();
  let accept!: (response: Response) => void;
  verify = () => new Promise((resolve) => (accept = resolve));
  const result = change();
  const refused = expect(result).rejects.toThrow(
    "Nothing was changed, because no code was entered.",
  );
  await enter();
  await waitFor(() => expect(to(VERIFY)).toHaveLength(1));
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  accept(ok({ second_factor_at: "x", fresh_until: "y" }));
  await refused;
  expect(to(CHANGE)).toHaveLength(1);
});

it("asks once for changes made together, and repeats each", async () => {
  mount();
  const results = Promise.all([change(), change()]);
  await enter();
  await results;
  expect(to(VERIFY)).toHaveLength(1);
  expect(to(CHANGE)).toHaveLength(4);
});

it("repeats a change bound to a profile with the access token renewed meanwhile", async () => {
  mount();
  const result = change({ bound: true });
  await screen.findByLabelText("6-digit code");
  // The token expires while the dialog is open: checking the code renews it.
  setRefreshToken("refresh-1");
  const accept = verify;
  verify = () =>
    sent.at(-1)?.token === "Bearer token-1" ? problem(401, "authentication_required") : accept();
  await enter();
  await result;
  expect(to(CHANGE).map((request) => request.token)).toEqual(["Bearer token-1", "Bearer token-2"]);
});

it("closes the dialog when the change it was for is withdrawn", async () => {
  mount();
  const page = new AbortController();
  const result = change({ signal: page.signal });
  const withdrawn = expect(result).rejects.toMatchObject({ name: "AbortError" });
  await screen.findByRole("dialog");
  act(() => page.abort());
  await withdrawn;
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
});

it("never repeats a change for someone else who signed in meanwhile", async () => {
  const view = mount();
  const result = change();
  const stopped = expect(result).rejects.toBeInstanceOf(StaleApiRequestContextError);
  await screen.findByRole("dialog");
  act(() => {
    setAccessToken(null);
    setAccessToken("token-other");
    auth.user = { id: 2 };
    view.rerender(host());
  });
  await stopped;
  expect(to(CHANGE)).toHaveLength(1);
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
});
