import type { WrappedControls } from "@/components/wrapped/WrappedLauncher";
import WrappedStory, { type WrappedReport } from "@/components/wrapped/WrappedStory";
import {
  useAdminInsightsActivity,
  useAdminInsightsTopProfiles,
} from "@/hooks/queries/admin/insights";
import { useT } from "@/i18n";
import { insightsHrefWith } from "./insightsHelpers";

export default function ServerWrapped(controls: WrappedControls) {
  const t = useT();
  const { year, tz } = controls;
  // A complete calendar year keeps Insights on monthly buckets even in January.
  const from = `${year}-01-01`;
  const to = `${year}-12-31`;
  const query = { range: "custom", from_date: from, to_date: to, tz } as const;
  const activity = useAdminInsightsActivity(query);
  const people = useAdminInsightsTopProfiles(query);
  let report: WrappedReport | undefined;
  if (activity.isSuccess && people.isSuccess) {
    const { summary, buckets } = activity.data;
    const months = Array<number>(12).fill(0);
    for (const bucket of buckets) {
      months[Number(bucket.label_date.slice(5, 7)) - 1] = bucket.watch_seconds;
    }
    report = {
      kind: "server",
      watch_seconds: summary.watch_seconds,
      estimated: summary.measured_watch_seconds < summary.watch_seconds,
      months,
      active_profiles: people.data.active_profiles,
      profiles: (people.data.top_profiles ?? []).slice(0, 5),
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
          count: people.data?.active_profiles ?? 0,
        }),
        audience: t("web.admin.insights.wrapped.audience"),
        people: t("web.admin.insights.wrapped.people"),
      }}
      report={report}
      error={activity.isError || people.isError}
      onRetry={() => {
        if (activity.isError) void activity.refetch();
        if (people.isError) void people.refetch();
      }}
    />
  );
}
