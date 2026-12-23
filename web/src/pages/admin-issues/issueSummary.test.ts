import { expect, it } from "vitest";

import type { AdminIssueDetail } from "@/api/v2/adminIssues";
import { t } from "@/i18n";
import { formatAdminIssueSummary } from "./issueSummary";

// Admins paste the summary into chats and public issue trackers.
it("leaves reporter names out of the summary", () => {
  const issue: AdminIssueDetail = {
    etag: '"issue:iss-1:1"',
    id: "iss-1",
    status: "open",
    category: "audio",
    target: { kind: "movie", content_id: "mov-1", title: "In Your Dreams", year: 2025 },
    version: null as unknown as AdminIssueDetail["version"],
    report_count: 1,
    tracker: { state: "none", synced_at: null },
    resolved_at: null,
    created_at: "2026-11-30T22:15:00Z",
    updated_at: "2026-11-30T22:15:00Z",
    reports: [
      {
        id: "rep-1",
        user_id: "1",
        profile_id: "p1",
        reporter_name: "Alex",
        description: "Audio out of sync.",
        created_at: "2026-11-30T22:15:00Z",
      },
    ],
    activity: [
      {
        id: "act-1",
        kind: "comment",
        audience: "report",
        report_id: "rep-1",
        author: "reporter",
        author_name: "Alex",
        body: "Still happens after seeking.",
        created_at: "2026-11-30T23:05:00Z",
      },
    ],
  };

  const summary = formatAdminIssueSummary(issue, { t });
  expect(summary).toContain("Audio out of sync.");
  expect(summary).toContain("Still happens after seeking.");
  expect(summary).not.toContain("Alex");
});
