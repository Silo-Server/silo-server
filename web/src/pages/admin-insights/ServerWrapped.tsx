import { useState } from "react";
import type { V2Result } from "@/api/v2/request";
import type { WrappedControls } from "@/components/wrapped/WrappedLauncher";
import WrappedStory, { type WrappedReport } from "@/components/wrapped/WrappedStory";
import {
  type AdminInsightsActivity,
  type AdminInsightsTitles,
  useAdminInsightsActivity,
  useAdminInsightsCapabilities,
  useAdminInsightsTitles,
  useAdminInsightsTopProfiles,
} from "@/hooks/queries/admin/insights";
import { useT } from "@/i18n";
import { insightsHrefWith } from "./insightsHelpers";
import { serverWrappedScenes } from "./ServerWrappedScenes";

interface Snapshot {
  year: number;
  tz: string;
  activity: AdminInsightsActivity;
  people: V2Result<"GET /api/v2/admin/insights/people">;
  titles?: AdminInsightsTitles;
}

export default function ServerWrapped(controls: WrappedControls) {
  const t = useT();
  const { year, tz } = controls;
  // A complete calendar year keeps Insights on monthly buckets even in January.
  const from = `${year}-01-01`;
  const to = `${year}-12-31`;
  const query = { range: "custom", from_date: from, to_date: to, tz } as const;
  // Insights tabs and widgets can refresh these same queries. Keep their
  // results from changing the active scene until the viewer switches year.
  const [snapshot, setSnapshot] = useState<Snapshot>();
  const enabled = snapshot?.year !== year || snapshot.tz !== tz;
  const capabilities = useAdminInsightsCapabilities();
  const activity = useAdminInsightsActivity(query, { enabled });
  const people = useAdminInsightsTopProfiles(query, { enabled });
  const hasTitles = capabilities.data?.titles === true;
  const titles = useAdminInsightsTitles(
    { ...query, sort: "watch_time", limit: 3 },
    { enabled: enabled && hasTitles },
  );
  if (snapshot && enabled) {
    setSnapshot(undefined);
  } else if (
    !snapshot &&
    activity.isSuccess &&
    !activity.isFetching &&
    people.isSuccess &&
    !people.isFetching &&
    !capabilities.isPending &&
    (!hasTitles || !titles.isFetching)
  ) {
    setSnapshot({
      year,
      tz,
      activity: activity.data,
      people: people.data,
      titles: hasTitles && titles.isSuccess ? titles.data : undefined,
    });
  }
  let report: WrappedReport | undefined;
  if (snapshot) {
    const { summary, buckets } = snapshot.activity;
    const months = Array<number>(12).fill(0);
    for (const bucket of buckets) {
      months[Number(bucket.label_date.slice(5, 7)) - 1] = bucket.watch_seconds;
    }
    report = {
      kind: "server",
      watch_seconds: summary.watch_seconds,
      estimated: summary.measured_watch_seconds < summary.watch_seconds,
      months,
      active_profiles: snapshot.people.active_profiles,
      profiles: (snapshot.people.top_profiles ?? []).slice(0, 5),
      peopleHref: insightsHrefWith(new URLSearchParams(), {
        tab: "people",
        range: "custom",
        from,
        to,
        tz,
      }),
    };
  }
  return (
    <WrappedStory
      {...controls}
      server={{
        title: t("web.admin.insights.wrapped.serverTitle"),
        coverage: t("web.admin.insights.wrapped.serverCoverage"),
        time: t("web.admin.insights.wrapped.serverTime"),
        rhythm: t("web.admin.insights.wrapped.serverRhythm"),
        profiles: t("web.admin.insights.wrapped.profiles", {
          count: snapshot?.people.active_profiles ?? 0,
        }),
        audience: t("web.admin.insights.wrapped.audience"),
        people: t("web.admin.insights.wrapped.people"),
        ...(snapshot &&
          serverWrappedScenes(
            snapshot.activity,
            snapshot.titles,
            snapshot.people.active_profiles,
            t,
          )),
      }}
      report={report}
      error={!snapshot && (activity.isError || people.isError)}
      onRetry={() => {
        if (activity.isError) void activity.refetch();
        if (people.isError) void people.refetch();
      }}
    />
  );
}
