/**
 * The preview's answer turned into what the builder draws: the guide lane's
 * cells, in the shape the viewer's guide draws them from, and the share of
 * movies and episodes.
 */
import type { AdminTvSchedulePreview } from "@/api/v2/adminTv";
import type { TVGuideCell, TVProgramSummary } from "@/api/v2/tv";
import { toGuideCell, type GuideCell } from "@/lib/tv/guide";

type PreviewSlot = AdminTvSchedulePreview["slots"][number];

/** A channel id for cells of a channel that may not exist yet. */
const PREVIEW_CHANNEL = "preview";

function cellOf(slot: PreviewSlot, index: number): TVGuideCell {
  if (slot.kind === "block") {
    return {
      status: "block",
      start_at: slot.start_at,
      end_at: slot.end_at,
      block: { start_at: slot.start_at, end_at: slot.end_at, program_count: slot.program_count },
    };
  }
  return {
    status: "program",
    start_at: slot.start_at,
    end_at: slot.end_at,
    program: {
      // A title can air twice in a day: its place in the row tells the two apart.
      id: `${slot.media_item_id ?? "slot"}:${index}`,
      channel_id: PREVIEW_CHANNEL,
      title: slot.title ?? "",
      start_at: slot.start_at,
      end_at: slot.end_at,
      categories: [],
      is_live: false,
      is_new: false,
      // The types the library gives its titles, as the guide colors them.
      ...(slot.media_type ? { kind: slot.media_type === "movie" ? "movie" : "series" } : {}),
      ...(slot.media_item_id ? { media_item_id: slot.media_item_id } : {}),
      ...(slot.subtitle ? { subtitle: slot.subtitle } : {}),
      ...(slot.season_number != null ? { season_number: slot.season_number } : {}),
      ...(slot.episode_number != null ? { episode_number: slot.episode_number } : {}),
      ...(slot.content_rating ? { rating: slot.content_rating } : {}),
    },
  };
}

export interface PreviewLane {
  cells: GuideCell[];
  /** What each title's cell adds to its program: the year, as the guide shows it. */
  summaries: Record<string, TVProgramSummary>;
  /** The slot each cell was made from, by the cell's key. */
  slotOf: Map<string, PreviewSlot>;
  fromMs: number;
  toMs: number;
}

/** The preview's guide row as cells the guide's own cell drawing takes. */
export function previewLane(
  preview: Pick<AdminTvSchedulePreview, "slots" | "from" | "to">,
): PreviewLane {
  const summaries: Record<string, TVProgramSummary> = {};
  const slotOf = new Map<string, PreviewSlot>();
  const cells = preview.slots.map((slot, index) => {
    const cell = toGuideCell(PREVIEW_CHANNEL, cellOf(slot, index));
    slotOf.set(cell.key, slot);
    if (slot.media_item_id && slot.year && slot.media_type === "movie") {
      summaries[slot.media_item_id] = {
        media_item_id: slot.media_item_id,
        title: slot.title ?? "",
        type: "movie",
        genres: [],
        year: slot.year,
      };
    }
    return cell;
  });
  return {
    cells,
    summaries,
    slotOf,
    fromMs: Date.parse(preview.from),
    toMs: Date.parse(preview.to),
  };
}

/** A length as the builder says it: whole minutes under two days, days with one decimal past that. */
export function spanParts(
  seconds: number,
): { unit: "minutes"; minutes: number } | { unit: "days"; days: number } {
  const DAY = 86_400;
  if (seconds < 2 * DAY) return { unit: "minutes", minutes: Math.max(1, Math.round(seconds / 60)) };
  return { unit: "days", days: Math.round((seconds / DAY) * 10) / 10 };
}
