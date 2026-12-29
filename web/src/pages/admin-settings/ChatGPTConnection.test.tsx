import { act, cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { ChatGPTConnection } from "./ChatGPTConnection";

const mocks = vi.hoisted(() => ({
  start: vi.fn(),
  complete: vi.fn(),
  success: vi.fn(),
  error: vi.fn(),
}));
vi.mock("@/hooks/queries/admin/chatgpt", () => ({
  useChatGPTAccountsChanging: () => false,
  useChatGPTStatus: () => ({
    data: {
      active_client_id: "",
      accounts: [],
      login_pending: false,
      login_result: "idle",
      attempt_id: "old-attempt",
    },
    dataUpdatedAt: 0,
    isFetching: false,
    isLoading: false,
    isError: false,
    refetch: vi.fn(),
  }),
  useStartChatGPTLogin: () => ({
    mutateAsync: mocks.start,
    reset: vi.fn(),
    isPending: false,
    data: {
      attempt_id: "fixture-state",
      expires_at: new Date(Date.now() + 600_000).toISOString(),
      authorization_url: "https://auth.openai.com/api/accounts/authorize?state=fixture-state",
      callback_uri: "http://127.0.0.1:51121/auth/callback",
    },
  }),
  useCompleteChatGPTLogin: () => ({
    mutateAsync: mocks.complete,
    reset: vi.fn(),
    isPending: false,
  }),
  useSelectChatGPTAccount: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useDisconnectChatGPTAccount: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useChatGPTModels: () => ({
    data: { models: [{ id: "gpt-6.1-sol", name: "GPT-6.1 Sol" }] },
    isLoading: false,
    isError: false,
    refetch: vi.fn(),
  }),
}));
vi.mock("sonner", () => ({ toast: { success: mocks.success, error: mocks.error } }));

/** Makes `mock` answer only when the returned function is called. */
function hold(mock: Mock) {
  let resolve!: (value: object) => void;
  mock.mockImplementation(
    () =>
      new Promise((done) => {
        resolve = done;
      }),
  );
  return (value: object) => resolve(value);
}

async function pasteCallback(url: string) {
  const user = userEvent.setup();
  const input = screen.getByRole("textbox", { name: "Final browser URL" }) as HTMLInputElement;
  await user.click(input);
  input.select();
  await user.paste(url);
}

/** Pastes the browser's callback URL for the fixture attempt and submits it. */
async function submitCallback() {
  await pasteCallback(
    "http://127.0.0.1:51121/auth/callback?state=fixture-state&code=auth-code&client_id=issued-app",
  );
  await userEvent.click(screen.getByRole("button", { name: "Connect ChatGPT" }));
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("ChatGPTConnection", () => {
  beforeEach(() => {
    setAccessToken("chatgpt-test");
    setProfileId("profile-a");
    for (const mock of Object.values(mocks)) mock.mockReset();
    mocks.start.mockResolvedValue({ attempt_id: "fixture-state" });
    mocks.complete.mockResolvedValue({
      beforeETag: "before",
      afterETag: "after",
      firstConnection: true,
    });
  });

  it.each(["cancel", "new attempt", "authority change", "unmount"])(
    "ignores a late successful completion after %s",
    async (ending) => {
      const resolve = hold(mocks.complete);
      const confirmed = vi.fn();
      const acceptTransition = vi.fn();
      const props = {
        model: "",
        onModelChange: vi.fn(),
        onConnectionConfirmed: confirmed,
        onSettingsTransitionStarted: vi.fn(() => acceptTransition),
      };
      const view = render(<ChatGPTConnection {...props} />);
      await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
      await submitCallback();
      if (ending === "authority change") {
        setProfileId("profile-b");
        view.rerender(<ChatGPTConnection {...props} />);
      } else if (ending === "unmount") {
        view.unmount();
      } else {
        await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
        if (ending === "new attempt") {
          await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
        }
      }
      await act(async () => {
        resolve({ beforeETag: "before", afterETag: "after", firstConnection: true });
      });
      expect(acceptTransition).not.toHaveBeenCalled();
      expect(confirmed).not.toHaveBeenCalled();
      expect(mocks.success).not.toHaveBeenCalled();
      expect(mocks.error).not.toHaveBeenCalled();
      expect(
        screen.queryByRole("heading", { name: "Your ChatGPT plan is connected" }),
      ).not.toBeInTheDocument();
    },
  );

  it("rejects an authorization link or unrelated callback before submitting", async () => {
    render(<ChatGPTConnection model="" onModelChange={vi.fn()} />);
    await userEvent.click(screen.getByRole("button", { name: "Continue with ChatGPT" }));
    for (const url of [
      "https://auth.openai.com/api/accounts/authorize?state=fixture-state",
      "https://example.test/auth/callback?state=fixture-state&code=auth-code",
      "http://127.0.0.1:51122/auth/callback?state=fixture-state&code=auth-code",
    ]) {
      await pasteCallback(url);
      await userEvent.click(screen.getByRole("button", { name: "Connect ChatGPT" }));
      expect(screen.getByRole("alert")).toHaveTextContent("Paste the full URL");
    }
    expect(mocks.complete).not.toHaveBeenCalled();
  });
});
