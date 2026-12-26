import { Layers } from "lucide-react";
import { useT, type Translate } from "@/i18n";
import { cn } from "@/lib/utils";
import { SEPARATOR } from "./channelName";
import {
  MIN_CELL_TEXT_WIDTH,
  MIN_EPISODE_AND_TIME_WIDTH,
  MIN_THUMBNAIL_WIDTH,
  MIN_TIME_WIDTH,
  episodeNameFloor,
  type GuideCellContent,
} from "./guideCell";
import { ProgramArtwork } from "./ProgramArtwork";
import { ProgramBadgeView } from "./ProgramBadge";

// A block cell at least this wide shows its mark beside the count.
const MIN_BLOCK_MARK_WIDTH = 170;

interface GuideCellBodyProps {
  content: GuideCellContent;
  /** How much of the cell's width is in view, past the channel column. */
  visibleWidth: number;
  /** One line of text, and no picture. */
  compact: boolean;
  /** Whether cells this wide may show a picture at all (not at phone width). */
  thumbnails: boolean;
  /** The cell holds the current time. */
  onNow?: boolean;
  /** An info mark shows at the cell's end while a mouse is over it: the text beside it makes room. */
  info?: boolean;
}

/** The inside of a guide cell: its picture when there is room, and its text. */
export function GuideCellBody(props: GuideCellBodyProps) {
  const t = useT();
  return <GuideCellBodyView {...props} t={t} />;
}

/** Same as `GuideCellBody`, reusing the parent row's translator to avoid per-cell context reads. */
export function GuideCellBodyView({
  t,
  content,
  visibleWidth,
  compact,
  thumbnails,
  onNow = false,
  info = false,
}: GuideCellBodyProps & { t: Translate }) {
  if (visibleWidth < MIN_CELL_TEXT_WIDTH) return null;
  const timeRange = t("web.tv.cell.timeRange", content.times);

  if (content.kind === "unavailable" || content.kind === "unlisted") {
    return (
      <div className="flex h-full min-w-0 items-center px-2.5">
        <span
          className={cn(
            "truncate text-sm leading-tight",
            content.kind === "unavailable" && "font-semibold",
          )}
        >
          {content.title}
        </span>
      </div>
    );
  }

  if (content.kind === "block") {
    // No picture and no title of its own: a count, and the run's times.
    return (
      <div className="flex h-full min-w-0 items-center gap-2.5 px-2.5">
        {/* The mark gives way to the count where there is not room for both. */}
        {visibleWidth >= MIN_BLOCK_MARK_WIDTH ? (
          <span
            aria-hidden="true"
            className="flex size-7 shrink-0 items-center justify-center rounded-md bg-[color-mix(in_srgb,var(--channel-tile,var(--muted-foreground))_30%,transparent)] text-[var(--channel-accent,var(--muted-foreground))] max-sm:hidden"
          >
            <Layers className="size-4" />
          </span>
        ) : null}
        {compact ? (
          // One line: the count. The ruler, the panel and the label give the times.
          <span className="truncate text-sm leading-tight font-semibold">{content.title}</span>
        ) : (
          <div className="flex min-w-0 flex-1 flex-col justify-center gap-0.5">
            <span className="truncate text-sm leading-tight font-semibold">{content.title}</span>
            <span
              className={cn(
                "text-muted-foreground truncate text-xs tabular-nums",
                info && "group-hover/cell:me-4",
              )}
            >
              {timeRange}
              {SEPARATOR}
              {content.length}
            </span>
          </div>
        )}
      </div>
    );
  }

  const { program, summary, episode } = content;
  // The few minutes left beside a phone's channel column can fit a title
  // without the year, flags and airing time. Keep the full spoken label.
  if (visibleWidth < MIN_TIME_WIDTH) {
    return (
      <div className="flex h-full min-w-0 items-center px-1">
        <span
          dir="auto"
          className={cn(
            "min-w-0 text-xs leading-tight font-semibold",
            compact ? "truncate" : "line-clamp-2 break-words",
          )}
        >
          {program.title}
        </span>
      </div>
    );
  }
  const picture =
    thumbnails &&
    !compact &&
    visibleWidth >= MIN_THUMBNAIL_WIDTH &&
    Boolean(summary?.backdrop_url || summary?.poster_url || program?.image_url);
  const textWidth = visibleWidth - (picture ? 88 : 0);
  const title = (
    <span className="flex min-w-0 items-center gap-1.5">
      <span dir="auto" className="truncate text-sm leading-tight font-semibold">
        {/* The panel and spoken label retain the year when the title needs the whole cell. */}
        {textWidth < 180 ? program.title : content.title}
      </span>
      <ProgramBadgeView t={t} program={program} onNow={onNow} />
    </span>
  );

  if (compact) {
    const { episodeCode, episodeName } = content;
    // One line, and no times: the ruler, the panel and the label give them.
    // The title and year take the width they need first. The episode gets
    // only what is left (it starts from no width and grows), so it never
    // shortens the title. Inside it, a part that does not fit whole wraps to
    // a second line, which the one-line height cuts off: the number is shown
    // whole or not at all, and the name is cut short, or dropped where only a
    // stub of it would show. The layout
    // does the fitting; no text is measured.
    return (
      <div
        className={cn("flex h-full min-w-0 items-center px-2.5", info && "group-hover/cell:pe-8")}
      >
        {title}
        {episodeCode || episodeName ? (
          <span
            data-testid="guide-cell-episode"
            className="text-muted-foreground flex h-4 min-w-0 flex-[1_1_0] flex-wrap overflow-hidden text-xs leading-4"
          >
            {/* The first thing on a line never wraps: this takes that place. */}
            <span aria-hidden="true" className="h-4 w-0" />
            {episodeCode ? (
              <span className="shrink-0 ps-2 whitespace-nowrap tabular-nums">{episodeCode}</span>
            ) : null}
            {episodeName ? (
              // The name shows only where a useful part of it fits (see
              // `episodeNameFloor`); else it wraps away and the number stands alone.
              <span
                data-testid="guide-cell-episode-name"
                className={cn(
                  "flex flex-[1_1_0] overflow-hidden whitespace-nowrap",
                  !episodeCode && "ps-2",
                )}
                style={{ minWidth: `${episodeNameFloor(episodeName) + (episodeCode ? 3 : 2)}ch` }}
              >
                {/* Outside the name's own direction: after a right-to-left
                    name's number the dot still comes first. */}
                {episodeCode ? <span className="shrink-0 whitespace-pre">{SEPARATOR}</span> : null}
                <span dir="auto" className="min-w-0 truncate">
                  {episodeName}
                </span>
              </span>
            ) : null}
          </span>
        ) : null}
      </div>
    );
  }

  return (
    <div className="flex h-full min-w-0 items-center gap-2.5 px-2.5">
      {picture ? (
        <ProgramArtwork
          summary={summary}
          image={program?.image_url}
          sizes="78px"
          className="aspect-video w-[78px] shrink-0 rounded-md"
        />
      ) : null}
      <div className="flex min-w-0 flex-1 flex-col justify-center gap-0.5">
        {title}
        {episode ? (
          <span
            className={cn(
              "text-muted-foreground flex min-w-0 text-xs",
              info && "group-hover/cell:pe-4",
            )}
          >
            <span dir="auto" className="truncate">
              {episode}
            </span>
            {visibleWidth >= MIN_EPISODE_AND_TIME_WIDTH ? (
              <span className="shrink-0 tabular-nums">
                {SEPARATOR}
                {timeRange}
              </span>
            ) : null}
          </span>
        ) : (
          // Keep a time whole at larger text sizes. A range or rating
          // that cannot fit wraps below the single visible line.
          <span
            className={cn(
              "text-muted-foreground flex h-4 min-w-0 flex-wrap overflow-hidden text-xs leading-4 tabular-nums",
              // Beside the mark the time is cut short, never dropped to the hidden line.
              info && "group-hover/cell:flex-nowrap group-hover/cell:pe-4",
            )}
          >
            <span aria-hidden="true" className="h-4 w-0" />
            <span
              className={cn(
                "shrink-0 whitespace-nowrap",
                info && "group-hover/cell:shrink group-hover/cell:truncate",
              )}
            >
              {textWidth < 150 ? content.times.start : timeRange}
            </span>
            {program.rating && textWidth >= 170 ? (
              <span
                className={cn(
                  "shrink-0 whitespace-pre",
                  info && "group-hover/cell:shrink-[99] group-hover/cell:overflow-hidden",
                )}
              >
                {SEPARATOR + program.rating}
              </span>
            ) : null}
          </span>
        )}
      </div>
    </div>
  );
}
