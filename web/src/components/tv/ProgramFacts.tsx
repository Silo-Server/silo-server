import { programKind } from "@/lib/tv/programKind";
import { Link } from "react-router";
import { Clock, ExternalLink, Play, Star } from "lucide-react";
import type { TVChannel, TVProgram, TVProgramSummary } from "@/api/v2/tv";
import { Button } from "@/components/ui/button";
import { useAppLanguage, useT } from "@/i18n";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { cn } from "@/lib/utils";
import { channelName, watchHref } from "./channelName";
import { useWatchEntry } from "./watchEntry";
import { slotLength } from "./programText";

const CHIP = "border-border rounded-md border px-1.5 py-0.5";

/** A guide's categories as given are not always tidy: no blanks, and each once. */
const kinds = (names: readonly string[]) => [
  ...new Set(names.map((name) => name.trim()).filter(Boolean)),
];

/**
 * A program's short facts as chips: rating, runtime, whether it is live, its
 * genres (or its guide's categories), whether it is new or a premiere, and
 * the star rating its guide gives. Its year is in its title.
 */
export function ProgramChips({
  program,
  onNow = true,
  summary,
}: {
  onNow?: boolean;
  program: Pick<TVProgram, "start_at" | "end_at" | "rating" | "is_new"> &
    Partial<Pick<TVProgram, "categories" | "is_live" | "is_premiere" | "star_rating" | "kind">>;
  summary: TVProgramSummary | undefined;
}) {
  const t = useT();
  useAppLanguage();
  const kind = programKind(program);
  const kindName = kind === "other" ? undefined : t(`web.tv.kind.${kind}`);
  const rating = summary?.content_rating || program.rating;
  const runtime = summary?.runtime
    ? formatRuntimeMinutes(summary.runtime)
    : slotLength(Date.parse(program.start_at), Date.parse(program.end_at));
  return (
    <ul className="flex list-none flex-wrap gap-1.5 text-xs font-semibold">
      {/* The program's kind in words, with the color the guide tints it by. */}
      {kindName === undefined ? null : (
        <li
          data-kind={kind}
          data-testid="program-kind"
          className={cn(CHIP, "inline-flex items-center gap-1.5")}
        >
          <span aria-hidden="true" className="tv-kind-swatch" />
          {kindName}
        </li>
      )}
      {rating ? <li className={CHIP}>{rating}</li> : null}
      {runtime ? (
        <li className={cn(CHIP, "text-muted-foreground tabular-nums")}>{runtime}</li>
      ) : null}
      {/* Broadcast as it happens, by the guide's word. */}
      {onNow && program.is_live ? (
        <li className="bg-destructive/10 text-destructive-label border-destructive/30 rounded-md border px-1.5 py-0.5 uppercase">
          {t("web.tv.detail.live")}
        </li>
      ) : null}
      {/* The library's genres, or the guide's categories where the library knows nothing. */}
      {kinds(summary?.genres.length ? summary.genres : (program.categories ?? []))
        .slice(0, 3)
        // Not said twice: a category that is the kind's own name is the kind's chip.
        .filter((genre) => genre.toLowerCase() !== kindName?.toLowerCase())
        .map((genre) => (
          <li key={genre} dir="auto" className={cn(CHIP, "text-muted-foreground")}>
            {genre}
          </li>
        ))}
      {program.is_premiere ? (
        <li className="bg-info/10 text-info-label border-info/30 rounded-md border px-1.5 py-0.5 uppercase">
          {t("web.tv.detail.premiere")}
        </li>
      ) : program.is_new ? (
        <li className="bg-info/10 text-info-label border-info/30 rounded-md border px-1.5 py-0.5 uppercase">
          {t("web.tv.onNow.new")}
        </li>
      ) : null}
      {program.star_rating ? (
        <li
          aria-label={t("web.tv.detail.starRating", { rating: program.star_rating })}
          className={cn(CHIP, "text-muted-foreground inline-flex items-center gap-1 tabular-nums")}
        >
          <Star aria-hidden="true" className="size-3 fill-current" />
          <span dir="ltr">{program.star_rating}</span>
        </li>
      ) : null}
    </ul>
  );
}

/** What a viewer can do with a program: watch its channel, open the title. */
export function ProgramActions({
  channel,
  onNow,
  scheduled,
  mediaItemId,
}: {
  channel: TVChannel;
  /** The program is on air: watching the channel shows it. */
  onNow: boolean;
  scheduled: boolean;
  mediaItemId: string | undefined;
}) {
  const watchEntry = useWatchEntry();
  const t = useT();
  return (
    <div className="flex flex-wrap items-center gap-2">
      {/* A program that is not on now cannot be watched: its channel can, as it is now. */}
      <Button
        asChild
        variant={scheduled && !onNow ? "outline" : "default"}
        className="rounded-full"
      >
        <Link
          to={watchHref(channel)}
          {...watchEntry}
          aria-label={t("web.tv.channel.watch", { channel: channelName(channel) })}
        >
          {scheduled ? (
            <Play className="fill-current" aria-hidden="true" />
          ) : (
            <Clock aria-hidden="true" />
          )}
          {t(
            onNow
              ? "web.tv.detail.watch"
              : scheduled
                ? "web.tv.detail.watchNow"
                : "web.tv.detail.watchChannel",
          )}
        </Link>
      </Button>
      {mediaItemId ? (
        <Button asChild variant="ghost" className="rounded-full">
          <Link to={`/item/${encodeURIComponent(mediaItemId)}`}>
            <ExternalLink aria-hidden="true" />
            {t("web.tv.detail.openInLibrary")}
          </Link>
        </Button>
      ) : null}
    </div>
  );
}
