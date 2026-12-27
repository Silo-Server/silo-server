// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import type { AuditLogEntry } from "@/api/types";
import { PlaybackSessionSummary } from "./AdminLogsPlaybackSummary";

afterEach(cleanup);

const auditRow = {
  id: 1,
  timestamp: "2026-12-27T02:34:51Z",
  playback_session_id: "demo-a",
} as AuditLogEntry;

function renderSummary(props: { appRows?: []; auditRows?: AuditLogEntry[] }) {
  return render(
    <PlaybackSessionSummary
      playbackSessionID="demo-a"
      appRows={undefined}
      auditRows={undefined}
      component=""
      onFilterFFmpeg={() => {}}
      {...props}
    />,
  );
}

function metric(label: string) {
  return screen.getByText(label).nextElementSibling?.textContent;
}

it("shows a list that has not loaded as not loaded, not as zero", () => {
  renderSummary({ auditRows: [auditRow] });
  expect(metric("Application Logs")).toBe("Count not loaded");
  expect(metric("FFmpeg Logs")).toBe("Count not loaded");
  expect(metric("Audit Logs")).toBe("1");
});

it("shows zero only for a loaded empty list", () => {
  renderSummary({ appRows: [], auditRows: undefined });
  expect(metric("Application Logs")).toBe("0");
  expect(metric("Audit Logs")).toBe("Count not loaded");
});
