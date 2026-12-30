// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { TriggerConfig } from "@/api/types";
import { setAccessToken } from "@/api/client";
import { jsonResponse } from "@/pages/admin-policy/policyTestUtils";
import { setDateTimeFormatPreferences } from "@/lib/datetime";
import { TaskScheduleZone, TriggerLocalTime } from "./TaskScheduleZone";

// The server is on UTC+05:30 and the browser on UTC-04:00: 9.5 hours behind.
beforeEach(() => {
  setAccessToken("access");
  setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "24h" });
  vi.spyOn(Date.prototype, "getTimezoneOffset").mockReturnValue(240);
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof fetch>(async () =>
      jsonResponse({ schedule_time_zone: { utc_offset: "+05:30", abbreviation: "IST" } }),
    ),
  );
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  setDateTimeFormatPreferences({ dateFormat: "auto", timeFormat: "auto" });
});

async function localTime(trigger: TriggerConfig) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <TaskScheduleZone triggers={[trigger]} />
      <TriggerLocalTime trigger={trigger} />
    </QueryClientProvider>,
  );
  await screen.findByText(/UTC\+5:30/);
  return screen.queryByText(/where you are/)?.textContent ?? null;
}

it.each([
  [{ type: "daily", time_of_day: "03:00" }, "That's 17:30 where you are."],
  [{ type: "weekly", day_of_week: 1, time_of_day: "12:15" }, "That's 02:45 where you are."],
  // Monday 03:00 there is Sunday here, which the text can't say.
  [{ type: "weekly", day_of_week: 1, time_of_day: "03:00" }, null],
] as [TriggerConfig, string | null][])("shows %o on the admin's clock", async (trigger, want) => {
  const got = await localTime(trigger);
  if (want === null) expect(got).toBeNull();
  else expect(got).toContain(want);
});
