import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { toast } from "sonner";
import { setAccessToken } from "@/api/client";
import { createAppIntl, setAppIntl } from "@/i18n/format";
import { useDeleteRequestIntegration } from "./requests";

vi.mock("sonner", () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const inProgress =
  "1 request is still in progress on this server. Let it finish, or disable the server first: deleting a disabled server marks it failed so it can be retried.";
const routed = "Routing still sends requests to this server (Anime); send them elsewhere first.";

// German messages inline: CI web tests carry only the en and en-XA catalogs.
const german = createAppIntl("de", {
  "error.conflict": [{ type: 0, value: "Das steht im Konflikt mit etwas, das bereits existiert." }],
  "error.validation_failed": [{ type: 0, value: "Die Eingabe ist ungültig." }],
  "web.admin.settings.requests.serverEditor.deleteInProgress": [
    { type: 0, value: "Auf diesem Server laufen noch Anfragen." },
  ],
  "web.admin.settings.requests.serverEditor.deleteRouted": [
    { type: 0, value: "Das Routing sendet noch Anfragen an diesen Server." },
  ],
});

beforeEach(() => {
  setAccessToken("synthetic-token");
  vi.mocked(toast.error).mockClear();
});

afterEach(() => {
  setAccessToken(null);
  vi.unstubAllGlobals();
  setAppIntl(createAppIntl("en", {}));
});

function refuse(status: number, type: string, detail: string) {
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(
      async () =>
        new Response(
          JSON.stringify({
            type: `https://siloserver.org/docs/api/v2/problems/${type}`,
            title: type,
            status,
            detail,
          }),
          { status, headers: { "Content-Type": "application/problem+json" } },
        ),
    ),
  );
}

async function deleteServer() {
  const client = new QueryClient();
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  const { result } = renderHook(() => useDeleteRequestIntegration(), { wrapper });
  await act(async () => {
    await result.current.mutateAsync({ id: "1", etag: '"synthetic"' }).catch(() => undefined);
  });
  return vi.mocked(toast.error).mock.calls.at(-1)?.[0];
}

it("says why a delete was refused in the interface's language", async () => {
  setAppIntl(german);
  refuse(409, "conflict", inProgress);
  expect(await deleteServer()).toBe("Auf diesem Server laufen noch Anfragen.");
  refuse(422, "validation_failed", routed);
  expect(await deleteServer()).toBe("Das Routing sendet noch Anfragen an diesen Server.");
});

it("keeps the server's own explanation in English", async () => {
  refuse(409, "conflict", inProgress);
  expect(await deleteServer()).toBe(inProgress);
  refuse(422, "validation_failed", routed);
  expect(await deleteServer()).toBe(routed);
});
