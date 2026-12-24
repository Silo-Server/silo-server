import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import { useChangeAccountPassword } from "./account";

function createHarness() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
  );
  return { wrapper };
}

function lastRequest(fetchMock: ReturnType<typeof vi.fn<typeof fetch>>) {
  const call = fetchMock.mock.calls[fetchMock.mock.calls.length - 1];
  if (!call) throw new Error("fetch was not called");
  return {
    url: String(call[0]),
    init: call[1] as RequestInit & { headers: Record<string, string> },
  };
}

const passwordChange = {
  current_password: "old password",
  new_password: "new password",
};

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account-token");
  setRefreshToken(null);
  setProfileId(null);
  setProfileToken(null);
});

describe("useChangeAccountPassword", () => {
  it("retains captured profile authority when a profile is selected", async () => {
    setProfileId("profile-1");
    setProfileToken("pin-token");
    const fetchMock = vi.fn<typeof fetch>(async () => {
      // A household profile switch while the write is in flight must not
      // re-author it: the headers were fixed when the user submitted.
      setProfileId("profile-2");
      setProfileToken(null);
      return new Response(null, { status: 204 });
    });
    vi.stubGlobal("fetch", fetchMock);
    const { result } = renderHook(() => useChangeAccountPassword(), createHarness());

    await act(() => result.current.mutateAsync(passwordChange));

    const { init } = lastRequest(fetchMock);
    expect(init.headers.Authorization).toBe("Bearer account-token");
    expect(init.headers["X-Profile-Id"]).toBe("profile-1");
    expect(init.headers["X-Profile-Token"]).toBe("pin-token");
  });
});
