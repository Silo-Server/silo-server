import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { NextUpPromptSetting } from "./NextUpPromptSetting";

const request = vi.hoisted(() => vi.fn());
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: request,
}));

afterEach(() => {
  setProfileId(null);
  setAccessToken(null);
  request.mockReset();
});

function Picker({ enabled = false }: { enabled?: boolean }) {
  const { save } = useProfileDefaultWriter(undefined);
  return (
    <NextUpPromptSetting enabled={enabled} seconds={30} offOffered disabled={false} save={save} />
  );
}

it("stops a Next Up choice when the viewer switches profiles during the seconds write", async () => {
  setAccessToken("test");
  setProfileId("first");
  request.mockImplementationOnce(async () => {
    setProfileId("second");
  });
  const user = userEvent.setup();
  render(
    <QueryClientProvider client={new QueryClient()}>
      <Picker />
    </QueryClientProvider>,
  );
  screen.getByRole("combobox").focus();
  await user.keyboard("1"); // Select 10 seconds by typing in the closed picker.
  expect(request.mock.calls.map(([, options]) => options.path.key)).toEqual([
    SETTING_KEYS.PLAYBACK_NEXT_UP_PROMPT_SECONDS,
  ]);
});
