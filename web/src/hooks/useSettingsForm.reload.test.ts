import { createElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import { useSettingsForm } from "./useSettingsForm";

// A refused settings save and the Reload that follows it, against a fake
// settings server with real query hooks and ETags.
vi.mock("sonner", () => ({ toast: { error: vi.fn(), dismiss: vi.fn() } }));
function fixture() {
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: 3 } },
  });
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children);
  return { client, wrapper };
}
const response = (body: unknown, status = 200, etag = '"displayed-v1"') =>
  new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json", ETag: etag },
  });
beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("test-admin");
  setRefreshToken(null);
  setProfileId("profile-a");
  setProfileToken("pin-a");
  onlineManager.setOnline(true);
});
afterEach(() => {
  cleanup();
  onlineManager.setOnline(true);
  vi.unstubAllGlobals();
});

it("lets a refused settings save through after a reload, keeping the edits only when it can vouch for all", async () => {
  let stored: Record<string, string> = {
    "branding.server_name": "Silo",
    "branding.login_subtitle": "Welcome",
    "server.log_level": "info",
  };
  let tag = '"tagA"';
  const writes: Array<{ values: Record<string, string>; tag: string }> = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === "PUT") {
        const values = JSON.parse(String(init.body)).values as Record<string, string>;
        const submittedTag = new Headers(init.headers).get("If-Match") ?? "";
        writes.push({ values, tag: submittedTag });
        if (submittedTag !== tag)
          return response(
            {
              type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
              title: "Precondition failed",
              status: 412,
            },
            412,
          );
        stored = { ...stored, ...values };
        tag = '"tagC"';
        return response({ values, restart_required: false }, 200, tag);
      }
      if (url.endsWith("/sensitive-status"))
        return response({ configured: ["email.smtp_password"], managed_by_env: [] });
      return response(stored, 200, tag);
    }),
  );
  const { result } = renderHook(
    () =>
      useSettingsForm({
        // server.log_level belongs to another page.
        keys: [
          "branding.server_name",
          "branding.login_subtitle",
          "download.artifact_dir",
          "email.smtp_host",
          "email.smtp_password",
        ],
      }),
    fixture(),
  );
  async function reloadAfterRefusal() {
    const action = vi.mocked(toast.error).mock.calls.at(-1)?.[1]?.action as
      | { onClick: (event: { preventDefault: () => void }) => void }
      | undefined;
    expect(action).toBeDefined();
    const preventDefault = vi.fn();
    const dismissals = vi.mocked(toast.dismiss).mock.calls.length;
    act(() => action?.onClick({ preventDefault }));
    expect(preventDefault).toHaveBeenCalled();
    await waitFor(() =>
      expect(vi.mocked(toast.dismiss).mock.calls.length).toBeGreaterThan(dismissals),
    );
  }
  await waitFor(() => expect(result.current.sensitiveStatusReady).toBe(true));
  await waitFor(() => expect(result.current.getValue("branding.server_name")).toBe("Silo"));

  // Every edit can be vouched for, so Reload keeps them all.
  act(() => result.current.setValue("branding.server_name", "Casa"));
  // Another administrator saves the subtitle, and a background read shows it
  // before this admin edits it in turn.
  stored = { ...stored, "branding.login_subtitle": "Hello" };
  tag = '"tagA2"';
  await act(async () => {
    await result.current.retryLoad();
  });
  await waitFor(() => expect(result.current.getValue("branding.login_subtitle")).toBe("Hello"));
  act(() => result.current.setValue("branding.login_subtitle", "Hello there"));
  // Unset, so no snapshot carries it.
  act(() => result.current.setValue("download.artifact_dir", "/srv/artifacts"));
  // The other administrator then saves a setting on another page.
  stored = { ...stored, "server.log_level": "warn" };
  tag = '"tagB"';
  for (let attempt = 0; attempt < 2; attempt++) {
    await act(async () => {
      await expect(result.current.save()).rejects.toBeInstanceOf(Error);
    });
  }
  expect(writes.map((write) => write.tag)).toEqual(['"tagA"', '"tagA"']);
  // Each refusal is reported once, by the form, with a way to reload.
  expect(vi.mocked(toast.error).mock.calls).toHaveLength(2);
  await reloadAfterRefusal();
  expect([...result.current.dirtyKeys].sort()).toEqual([
    "branding.login_subtitle",
    "branding.server_name",
    "download.artifact_dir",
  ]);
  await act(async () => {
    await result.current.save();
  });
  expect(writes.at(-1)).toEqual({
    values: {
      "branding.server_name": "Casa",
      "branding.login_subtitle": "Hello there",
      "download.artifact_dir": "/srv/artifacts",
    },
    tag: '"tagB"',
  });
  expect(result.current.dirtyCount).toBe(0);

  // A new mail server with a new password for it: nothing here can tell
  // whether the saved password changed, so Reload undoes every edit rather
  // than save the server without the password it was entered with.
  act(() => result.current.setValue("branding.server_name", "Villa"));
  act(() => result.current.setValue("email.smtp_host", "mail.example.invalid"));
  act(() => result.current.setValue("email.smtp_password", "new-secret"));
  stored = { ...stored, "server.log_level": "error" };
  tag = '"tagD"';
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  await reloadAfterRefusal();
  expect(result.current.dirtyCount).toBe(0);
  expect(result.current.getValue("branding.server_name")).toBe("Casa");
  expect(result.current.getValue("email.smtp_host")).toBe("");
  expect(result.current.getValue("email.smtp_password")).toBe("");

  // A setting on this page that this admin didn't edit changes: the edits
  // were made against a page that is gone, so Reload undoes them too.
  act(() => result.current.setValue("download.artifact_dir", "/srv/other"));
  stored = { ...stored, "branding.login_subtitle": "Changed again" };
  tag = '"tagE"';
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  await reloadAfterRefusal();
  expect(result.current.dirtyCount).toBe(0);
  expect(result.current.getValue("branding.login_subtitle")).toBe("Changed again");
  expect(result.current.getValue("download.artifact_dir")).toBe("/srv/artifacts");

  // The same goes for a setting the page shows without managing it.
  expect(result.current.getValue("server.log_level")).toBe("error");
  act(() => result.current.setValue("branding.server_name", "Villa"));
  stored = { ...stored, "server.log_level": "debug" };
  tag = '"tagF"';
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  await reloadAfterRefusal();
  expect(result.current.dirtyCount).toBe(0);
});

it("keeps every edit when a reload after a refused save can't read which secrets are set, and checks the page from before it on a retry", async () => {
  let stored = { "branding.server_name": "Silo", "server.log_level": "info" };
  let tag = '"tagA"';
  let statusFails = false;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === "PUT")
        return response(
          {
            type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
            title: "Precondition failed",
            status: 412,
          },
          412,
        );
      if (url.endsWith("/sensitive-status"))
        return statusFails
          ? response(
              {
                type: "https://siloserver.org/docs/api/v2/problems/internal_error",
                title: "Internal error",
                status: 500,
              },
              500,
            )
          : response({ configured: [], managed_by_env: [] });
      return response(stored, 200, tag);
    }),
  );
  const { result } = renderHook(
    () =>
      useSettingsForm({
        keys: ["branding.server_name", "server.log_level", "download.artifact_dir"],
      }),
    fixture(),
  );
  await waitFor(() => expect(result.current.sensitiveStatusReady).toBe(true));
  await waitFor(() => expect(result.current.getValue("branding.server_name")).toBe("Silo"));
  act(() => result.current.setValue("branding.server_name", "Casa"));
  // Unset, so no snapshot carries it: only the status tells it from a secret.
  act(() => result.current.setValue("download.artifact_dir", "/srv/artifacts"));
  // Another administrator changes a setting on this page that this admin
  // didn't edit.
  stored = { ...stored, "server.log_level": "warn" };
  tag = '"tagB"';
  statusFails = true;
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  const action = vi.mocked(toast.error).mock.calls.at(-1)?.[1]?.action as
    | { onClick: (event: { preventDefault: () => void }) => void }
    | undefined;
  const failures = vi.mocked(toast.error).mock.calls.length;
  act(() => action?.onClick({ preventDefault() {} }));
  await waitFor(() => expect(vi.mocked(toast.error).mock.calls.length).toBeGreaterThan(failures));

  expect([...result.current.dirtyKeys].sort()).toEqual([
    "branding.server_name",
    "download.artifact_dir",
  ]);
  expect(result.current.getValue("download.artifact_dir")).toBe("/srv/artifacts");
  expect(toast.dismiss).not.toHaveBeenCalled();

  // The failed reload already shows the other change. A retry still finds the
  // edits were made against the page before it, and undoes them.
  statusFails = false;
  act(() => action?.onClick({ preventDefault() {} }));
  await waitFor(() => expect(toast.dismiss).toHaveBeenCalled());
  expect(result.current.dirtyCount).toBe(0);
  expect(result.current.getValue("server.log_level")).toBe("warn");
});

it("leaves the edits alone when a save starts while a reload after a refused save is reading", async () => {
  let stored = { "branding.server_name": "Silo", "branding.login_subtitle": "Welcome" };
  let tag = '"tagA"';
  let release = () => {};
  const statusHeld = new Promise<void>((resolve) => {
    release = resolve;
  });
  let holdStatus = false;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === "PUT")
        return response(
          {
            type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
            title: "Precondition failed",
            status: 412,
          },
          412,
        );
      if (url.endsWith("/sensitive-status")) {
        if (holdStatus) await statusHeld;
        return response({ configured: [], managed_by_env: [] });
      }
      return response(stored, 200, tag);
    }),
  );
  const { client, wrapper } = fixture();
  const { result } = renderHook(
    () =>
      useSettingsForm({
        keys: ["branding.server_name", "branding.login_subtitle", "download.artifact_dir"],
      }),
    { wrapper },
  );
  await waitFor(() => expect(result.current.sensitiveStatusReady).toBe(true));
  await waitFor(() => expect(result.current.getValue("branding.server_name")).toBe("Silo"));
  act(() => result.current.setValue("branding.server_name", "Casa"));
  // A change on this page, so a reload that went ahead would undo every edit.
  stored = { ...stored, "branding.login_subtitle": "Hello" };
  tag = '"tagB"';
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  const action = vi.mocked(toast.error).mock.calls.at(-1)?.[1]?.action as
    | { onClick: (event: { preventDefault: () => void }) => void }
    | undefined;
  holdStatus = true;
  act(() => action?.onClick({ preventDefault() {} }));
  await waitFor(() => expect(client.isFetching()).toBe(1));
  // While the reload waits for the secret status, the admin edits again and
  // saves, and that save is refused too.
  act(() => result.current.setValue("download.artifact_dir", "/srv/artifacts"));
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  act(() => release());
  await waitFor(() => expect(client.isFetching()).toBe(0));

  expect([...result.current.dirtyKeys].sort()).toEqual([
    "branding.server_name",
    "download.artifact_dir",
  ]);
  expect(result.current.getValue("download.artifact_dir")).toBe("/srv/artifacts");
  expect(toast.dismiss).not.toHaveBeenCalled();
});

it.each<{ change: string; stored: Record<string, string>; env: Record<string, string> }>([
  {
    change: "another administrator changes the edited setting",
    stored: { "catalog.search.meilisearch.url": "http://theirs:7700" },
    env: {},
  },
  {
    // The value stays the same, but the field is locked and its draft is
    // dropped, which would leave the key to be saved beside the old address.
    change: "the environment takes over one of two edits that go together",
    stored: {},
    env: { "catalog.search.meilisearch.url": "SILO_MEILISEARCH_URL" },
  },
])("undoes every edit on a reload after $change", async ({ stored: changed, env }) => {
  const url = "catalog.search.meilisearch.url";
  const apiKey = "catalog.search.meilisearch.api_key";
  let stored: Record<string, string> = { [url]: "http://saved:7700" };
  let tag = '"tagA"';
  let envVars: Record<string, string> = {};
  vi.stubGlobal(
    "fetch",
    vi.fn(async (path: string, init?: RequestInit) => {
      if (init?.method === "PUT")
        return response(
          {
            type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
            title: "Precondition failed",
            status: 412,
          },
          412,
        );
      if (path.endsWith("/sensitive-status"))
        return response({
          configured: [],
          managed_by_env: Object.keys(envVars),
          managed_by_env_vars: envVars,
        });
      return response(stored, 200, tag);
    }),
  );
  const { result } = renderHook(() => useSettingsForm({ keys: [url, apiKey] }), fixture());
  await waitFor(() => expect(result.current.sensitiveStatusReady).toBe(true));
  await waitFor(() => expect(result.current.getValue(url)).toBe("http://saved:7700"));
  act(() => result.current.setValue(url, "http://mine:7700"));
  act(() => result.current.setValue(apiKey, "key-for-mine"));
  stored = { ...stored, ...changed };
  envVars = env;
  tag = '"tagB"';
  await act(async () => {
    await expect(result.current.save()).rejects.toBeInstanceOf(Error);
  });
  const action = vi.mocked(toast.error).mock.calls.at(-1)?.[1]?.action as
    | { onClick: (event: { preventDefault: () => void }) => void }
    | undefined;
  act(() => action?.onClick({ preventDefault() {} }));
  await waitFor(() => expect(toast.dismiss).toHaveBeenCalled());

  expect(result.current.dirtyKeys).toEqual([]);
  expect(result.current.getValue(url)).toBe(stored[url]);
  expect(result.current.getValue(apiKey)).toBe("");
});

it("saves an edit made after Discard over what the save in flight then wrote", async () => {
  let stored: Record<string, string> = { "server.log_level": "info" };
  let tag = '"tagA"';
  let release = () => {};
  const held = new Promise<void>((resolve) => {
    release = resolve;
  });
  const tags: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === "PUT") {
        tags.push(new Headers(init.headers).get("If-Match") ?? "");
        if (tags.length === 1) await held;
        const values = JSON.parse(String(init.body)).values as Record<string, string>;
        stored = { ...stored, ...values };
        tag = '"tagB"';
        return response({ values, restart_required: false }, 200, tag);
      }
      if (url.endsWith("/sensitive-status"))
        return response({ configured: [], managed_by_env: [] });
      return response(stored, 200, tag);
    }),
  );
  const { result } = renderHook(() => useSettingsForm({ keys: ["server.log_level"] }), fixture());
  await waitFor(() => expect(result.current.sensitiveStatusReady).toBe(true));
  await waitFor(() => expect(result.current.getValue("server.log_level")).toBe("info"));
  act(() => result.current.setValue("server.log_level", "warn"));
  let first: Promise<void> | undefined;
  act(() => {
    first = result.current.save();
  });
  await waitFor(() => expect(tags).toHaveLength(1));
  act(() => result.current.discard());
  act(() => result.current.setValue("server.log_level", "error"));
  await act(async () => {
    release();
    await first;
  });
  expect(result.current.getValue("server.log_level")).toBe("error");
  await act(async () => {
    await result.current.save();
  });

  expect(tags).toEqual(['"tagA"', '"tagB"']);
});

it("applies a switch over the version the save just before it wrote", async () => {
  let stored: Record<string, string> = {
    "auth.app_key_sign_in": "false",
    "auth.email_match": "false",
  };
  let version = 1;
  const tags: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (init?.method === "PUT") {
        tags.push(new Headers(init.headers).get("If-Match") ?? "");
        const values = JSON.parse(String(init.body)).values as Record<string, string>;
        stored = { ...stored, ...values };
        version++;
        return response({ values, restart_required: false }, 200, `"v${version}"`);
      }
      if (url.endsWith("/sensitive-status"))
        return response({ configured: [], managed_by_env: [] });
      return response(stored, 200, `"v${version}"`);
    }),
  );
  const { result } = renderHook(() => useSettingsForm({ keys: Object.keys(stored) }), fixture());
  await waitFor(() => expect(result.current.sensitiveStatusReady).toBe(true));
  await waitFor(() => expect(result.current.loaded).toBe(true));
  act(() => result.current.setValue("auth.email_match", "true"));
  await act(async () => {
    await result.current.save();
  });
  await act(async () => {
    await result.current.apply({ "auth.app_key_sign_in": "true" });
  });

  expect(tags).toEqual(['"v1"', '"v2"']);
});
