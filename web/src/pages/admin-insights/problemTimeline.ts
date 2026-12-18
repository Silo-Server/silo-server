import type { MessageKey } from "@/locales/keys";
import type { AdminInsightsProblemsPage } from "@/hooks/queries/admin/insights";
import { isoCalendarDateInTz } from "./insightsHelpers";

type Timeline = Pick<AdminInsightsProblemsPage, "from" | "to" | "tz" | "timeline">;
type CountField = Exclude<keyof NonNullable<Timeline["timeline"]>[number], "date">;
type Kind = { label: MessageKey; field: CountField };
export const PROBLEM_KINDS = {
  failed_start: { label: "web.admin.insights.problems.kind.failedStart", field: "failed_starts" },
  heavy_buffering: {
    label: "web.admin.insights.problems.kind.heavyBuffering",
    field: "heavy_buffering",
  },
  ended_before_picture: {
    label: "web.admin.insights.problems.kind.endedBeforePicture",
    field: "ended_before_picture",
  },
} as const satisfies Record<AdminInsightsProblemsPage["problems"][number]["kind"], Kind>;

export const REFUSAL_KINDS = {
  fault: { label: "web.admin.insights.problems.kind.fault", field: "fault" },
  not_supported: { label: "web.admin.insights.problems.kind.notSupported", field: "not_supported" },
  policy: { label: "web.admin.insights.problems.kind.policy", field: "policy" },
} as const satisfies Record<AdminInsightsProblemsPage["refusals"][number]["kind"], Kind>;

const DAY = 86_400_000;

export function buildProblemTimeline(
  { from, to, tz, timeline = [] }: Timeline,
  fields: readonly CountField[],
) {
  // Arithmetic on local date labels keeps a day the same width across DST changes.
  const first = Date.parse(isoCalendarDateInTz(from, tz)!);
  const last = Date.parse(isoCalendarDateInTz(new Date(Date.parse(to) - 1).toISOString(), tz)!);
  const days = (last - first) / DAY + 1;
  const stride = Math.max(1, Math.ceil(days / 30)) * DAY;
  const buckets = Array.from({ length: Math.ceil((days * DAY) / stride) }, (_, index) => ({
    t: first + index * stride,
    end: Math.min(last, first + (index + 1) * stride - DAY),
    segments: fields.map(() => 0),
  }));
  for (const row of timeline) {
    const bucket = buckets[Math.floor((Date.parse(row.date) - first) / stride)];
    if (!bucket) continue;
    fields.forEach((field, index) => {
      bucket.segments[index] = (bucket.segments[index] ?? 0) + row[field];
    });
  }
  return { buckets };
}
