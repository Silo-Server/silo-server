import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import { useState } from "react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { useAdminServerSettings } from "@/hooks/queries/admin/settings";
import { ChatGPTConnection } from "./ChatGPTConnection";

const toasts = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
vi.mock("sonner", () => ({ toast: toasts }));

const SAVED = {
  "ai.auth_mode": "chatgpt",
  "ai.chat_model": "model-a",
  "ai.reasoning_effort": "high",
  "understory.chat_model": "model-a",
};
const REVIEW = "ChatGPT connected. Review your text model settings.";
const LOGIN = {
  attempt_id: "attempt",
  authorization_url: "https://auth.openai.com/authorize",
  callback_uri: "http://127.0.0.1:51121/auth/callback",
};

/** The server: an account change writes `next` over the saved settings. */
let server: {
  settings: Record<string, string>;
  tag: string;
  beforeTag: string;
  next: Record<string, string>;
  refuse: boolean;
  active: string;
  connectedAttempt: string;
  deletes: string[];
  /** Holds back the status read that follows an account change. */
  statusRefresh?: Promise<Response | undefined>;
  /** Holds back the answer to a switch the server has already made. */
  switchReply?: Promise<void>;
  /** The server switches accounts, but its answer is an error. */
  replyLost?: boolean;
  /** Holds back the next status read, which answers with the accounts from when it began. */
  slowRead?: Promise<void>;
};

function reply(body: unknown, headers: Record<string, string> = {}, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json", ...headers },
  });
}

function activate(clientID: string) {
  server.active = clientID;
  server.settings = { ...server.settings, ...server.next };
  server.tag = '"after"';
  return {
    "X-Silo-Settings-Before-ETag": server.beforeTag,
    "X-Silo-Settings-After-ETag": server.tag,
  };
}

function status() {
  return {
    active_client_id: server.active,
    accounts: ["one", "two"].map((id) => ({
      client_id: id,
      email: `${id}@example.test`,
      connected: true,
    })),
    login_pending: false,
    login_result: server.connectedAttempt ? "connected" : "idle",
    attempt_id: server.connectedAttempt,
  };
}

async function handle(input: string, init?: RequestInit) {
  const path = new URL(String(input), "http://localhost").pathname;
  if (path.endsWith("/settings/effective")) return reply(server.settings, { ETag: server.tag });
  if (path.endsWith("/chatgpt/models")) return reply({ models: [] });
  if (path.endsWith("/chatgpt/login"))
    return reply({ ...LOGIN, expires_at: new Date(Date.now() + 600_000).toISOString() });
  if (path.endsWith("/login/complete")) {
    server.connectedAttempt = LOGIN.attempt_id;
    return reply({}, activate("two"));
  }
  if (path.endsWith("/select")) {
    if (server.refuse) return reply({ title: "Unavailable", status: 503 }, {}, 503);
    const headers = activate("two");
    await server.switchReply;
    if (server.replyLost) return reply({ title: "Unavailable", status: 503 }, {}, 503);
    return reply(status(), headers);
  }
  if (init?.method === "DELETE") {
    server.deletes.push(path.split("/").at(-1)!);
    return reply({ revocation_confirmed: true });
  }
  if (path.endsWith("/admin/ai/chatgpt") && server.slowRead) {
    const [before, held] = [status(), server.slowRead];
    server.slowRead = undefined;
    await held;
    return reply(before);
  }
  if (path.endsWith("/admin/ai/chatgpt") && server.active === "two" && server.statusRefresh)
    return (await server.statusRefresh) ?? reply(status());
  return reply(status());
}

function Page({ inUse }: { inUse: boolean }) {
  // Choosing another provider in the form unmounts the panel.
  const [shown, setShown] = useState(true);
  const loaded = useAdminServerSettings().data;
  return (
    <>
      <button onClick={() => setShown(!shown)}>Toggle provider</button>
      {loaded && shown ? (
        <ChatGPTConnection model="" onModelChange={vi.fn()} inUse={inUse} />
      ) : null}
    </>
  );
}

let client: QueryClient;
async function open({ inUse = true } = {}) {
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <Page inUse={inUse} />
    </QueryClientProvider>,
  );
  return screen.findByRole("combobox", { name: "ChatGPT account" });
}

async function switchAccount() {
  await userEvent.click(await open());
  await userEvent.click(await screen.findByRole("option", { name: /two@example\.test/ }));
}

beforeEach(() => {
  // Radix's select calls these; jsdom doesn't implement them.
  Element.prototype.hasPointerCapture = () => false;
  Element.prototype.scrollIntoView = () => {};
  setAccessToken("test-admin");
  setProfileId("profile-a");
  toasts.success.mockReset();
  toasts.error.mockReset();
  server = {
    settings: SAVED,
    tag: '"before"',
    beforeTag: '"before"',
    next: {},
    refuse: false,
    active: "one",
    connectedAttempt: "",
    deletes: [],
  };
  vi.stubGlobal("fetch", vi.fn(handle));
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it.each([
  [
    "every model setting",
    { "ai.chat_model": "model-b", "ai.reasoning_effort": "", "understory.chat_model": "" },
    "The saved text model is now model-b. The saved reasoning level is now Provider default. Understory now uses the text model.",
  ],
  [
    "only the Understory model",
    { "understory.chat_model": "" },
    "Understory now uses the text model.",
  ],
])("says what a switch changed: %s", async (_name, next, description) => {
  server.next = next;
  await switchAccount();
  await waitFor(() => expect(toasts.success).toHaveBeenCalledOnce());
  expect(toasts.success).toHaveBeenCalledWith(REVIEW, expect.objectContaining({ description }));
});

it("asks for a review without naming changes when someone else saved first", async () => {
  server.next = { "ai.chat_model": "model-b" };
  server.beforeTag = '"competitor"';
  await switchAccount();
  await waitFor(() => expect(toasts.success).toHaveBeenCalledOnce());
  expect(toasts.success.mock.calls[0]?.[1]).toMatchObject({ description: undefined });
});

it("stays quiet when a switch keeps the models, and reports only the error when it fails", async () => {
  await switchAccount();
  await waitFor(() => expect(screen.getByText(/Using ChatGPT plan · /)).toHaveTextContent("two"));
  await waitFor(() => expect(client.isMutating()).toBe(0));
  cleanup();
  server.active = "one";
  server.refuse = true;
  await switchAccount();
  await waitFor(() => expect(toasts.error).toHaveBeenCalledOnce());
  expect(toasts.success).not.toHaveBeenCalled();
});

it("adds a sign-in's changes to the toast the status poll already showed", async () => {
  server.next = { "ai.chat_model": "model-b" };
  await open();
  await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
  await userEvent.click(await screen.findByRole("textbox", { name: "Final browser URL" }));
  await userEvent.paste(`${LOGIN.callback_uri}?state=s&code=c`);
  await userEvent.click(screen.getByRole("button", { name: "Connect ChatGPT" }));
  await waitFor(() =>
    expect(toasts.success).toHaveBeenLastCalledWith(
      REVIEW,
      expect.objectContaining({ description: "The saved text model is now model-b." }),
    ),
  );
  // Every call updates the same toast.
  expect(new Set(toasts.success.mock.calls.map(([, options]) => options.id)).size).toBe(1);
});

it("disconnects the account in use only after confirmation", async () => {
  await open();
  const ask = async () => {
    await userEvent.click(screen.getByRole("button", { name: "Disconnect" }));
    return within(await screen.findByRole("alertdialog"));
  };
  await userEvent.click((await ask()).getByRole("button", { name: "Cancel" }));
  expect(server.deletes).toEqual([]);

  // Another admin switches accounts while the question is open.
  await ask();
  server.active = "two";
  await act(() => client.invalidateQueries());
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  expect(server.deletes).toEqual([]);

  await userEvent.click((await ask()).getByRole("button", { name: "Disconnect" }));
  await waitFor(() => expect(server.deletes).toEqual(["two"]));

  // An account that isn't in use has nothing to interrupt.
  await userEvent.click(screen.getByRole("button", { name: "Disconnect one@example.test" }));
  await waitFor(() => expect(server.deletes).toEqual(["two", "one"]));
});

it("disconnects without a question while the saved text provider isn't the plan", async () => {
  await open({ inUse: false });
  await userEvent.click(screen.getByRole("button", { name: "Disconnect" }));
  await waitFor(() => expect(server.deletes).toEqual(["one"]));
  expect(screen.queryByRole("alertdialog")).toBeNull();
});

it.each(["arrives late", "fails"])(
  "won't disconnect an account a switch just activated while the refresh %s",
  async (refresh) => {
    let settle!: (response?: Response) => void;
    server.statusRefresh = new Promise((resolve) => (settle = resolve));
    await switchAccount();
    await waitFor(() => expect(server.active).toBe("two"));
    // The page still lists the first account as the one in use.
    const destination = screen.getByRole("button", { name: "Disconnect two@example.test" });
    await userEvent.click(destination);
    expect(server.deletes).toEqual([]);

    const failed = refresh === "fails";
    await act(async () => settle(failed ? reply({ status: 503 }, {}, 503) : undefined));
    await waitFor(() => expect(client.isMutating()).toBe(0));
    if (failed) {
      await userEvent.click(destination);
      expect(server.deletes).toEqual([]);
      server.statusRefresh = undefined;
      await userEvent.click(screen.getByRole("button", { name: "Retry" }));
    }
    await userEvent.click(await screen.findByRole("button", { name: "Disconnect" }));
    await screen.findByRole("alertdialog");
    expect(server.deletes).toEqual([]);
  },
);

it.each([
  ["while the switch is pending", "succeeds"],
  ["while the switch is pending", "fails"],
  ["after the switch finished", "succeeds"],
  ["after the switch finished", "fails"],
])(
  "won't disconnect the new account when reopened %s and the refresh %s",
  async (when, refresh) => {
    const toggle = () => userEvent.click(screen.getByRole("button", { name: "Toggle provider" }));
    const disconnectNew = () =>
      userEvent.click(screen.getByRole("button", { name: "Disconnect two@example.test" }));
    let settle!: (response?: Response) => void;
    server.statusRefresh = new Promise((resolve) => (settle = resolve));
    let finishSwitch!: () => void;
    server.switchReply = new Promise((resolve) => (finishSwitch = resolve));
    await switchAccount();
    await waitFor(() => expect(server.active).toBe("two"));
    await toggle();
    if (when === "after the switch finished") {
      // Nothing shows the accounts, so the switch leaves the old list cached.
      finishSwitch();
      await waitFor(() => expect(client.isMutating()).toBe(0));
    }
    await toggle();
    await disconnectNew();
    expect(server.deletes).toEqual([]);

    finishSwitch();
    const failed = refresh === "fails";
    await act(async () => settle(failed ? reply({ status: 503 }, {}, 503) : undefined));
    await waitFor(() => expect(client.isMutating()).toBe(0));
    if (failed) {
      await screen.findByRole("button", { name: "Retry" });
      await disconnectNew();
      // Reopening after the failure still shows the old list.
      server.statusRefresh = new Promise((resolve) => (settle = resolve));
      await toggle();
      await toggle();
      await disconnectNew();
      expect(server.deletes).toEqual([]);
      await act(async () => settle());
    }
    await userEvent.click(await screen.findByRole("button", { name: "Disconnect" }));
    await screen.findByRole("alertdialog");
    expect(server.deletes).toEqual([]);
  },
);

it("won't confirm a disconnect once the accounts can't be loaded", async () => {
  await open();
  await userEvent.click(screen.getByRole("button", { name: "Disconnect" }));
  const dialog = within(await screen.findByRole("alertdialog"));
  server.active = "two";
  server.statusRefresh = Promise.resolve(reply({ status: 503 }, {}, 503));
  await act(() => client.invalidateQueries());
  await userEvent.click(dialog.getByRole("button", { name: "Disconnect" }));
  expect(server.deletes).toEqual([]);
  expect(dialog.getByRole("alert")).toHaveTextContent("Could not load the ChatGPT connection.");
});

it.each([
  ["succeeds while the panel is closed", { lost: false, closed: true }],
  ["loses its reply while the panel is closed", { lost: true, closed: true }],
  ["succeeds while the panel is open", { lost: false, closed: false }],
])("ignores a read from before a switch that %s", async (_name, { lost, closed }) => {
  const toggle = () => userEvent.click(screen.getByRole("button", { name: "Toggle provider" }));
  let finishRead!: () => void;
  let finishSwitch!: () => void;
  await open();
  server.slowRead = new Promise((resolve) => (finishRead = resolve));
  act(() => void client.invalidateQueries());
  await waitFor(() => expect(server.slowRead).toBeUndefined());
  server.switchReply = new Promise((resolve) => (finishSwitch = resolve));
  server.replyLost = lost;
  await userEvent.click(screen.getByRole("combobox", { name: "ChatGPT account" }));
  await userEvent.click(await screen.findByRole("option", { name: /two@example\.test/ }));
  await waitFor(() => expect(server.active).toBe("two"));
  if (closed) await toggle();
  finishSwitch();
  await waitFor(() => expect(client.isMutating()).toBe(0));

  if (closed) await toggle();
  await act(async () => finishRead());
  await waitFor(() => expect(client.isFetching()).toBe(0));
  // The old answer would list the new account as idle, with a one-click button.
  expect(screen.queryByRole("button", { name: "Disconnect two@example.test" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Disconnect" }));
  await screen.findByRole("alertdialog");
  expect(server.deletes).toEqual([]);
});
