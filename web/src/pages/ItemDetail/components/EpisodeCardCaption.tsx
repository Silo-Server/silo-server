import type { ReactNode } from "react";
import type { EpisodeListItem } from "@/api/types";
import { useClampCut } from "@/hooks/useClampCut";
import { useAppLanguage } from "@/i18n";
import { cn } from "@/lib/utils";
import EpisodeRangeBadge from "@/components/EpisodeRangeBadge";
import { episodeRangeCount } from "@/lib/episodeRange";
import MachineTranslatedLabel from "./MachineTranslatedLabel";
import { hasMachineTranslation } from "./machineTranslation";
import {
  episodeCardMetadata,
  episodeCardSpokenTitle,
  episodeCardTitleParts,
} from "./episodeCardText";

interface EpisodeCardCaptionProps {
  episode: EpisodeListItem;
  /** The series' episode labels; "air_date" drops the S01E02 code. */
  episodeLabels?: string;
  /** Spoiler protection leaves the description out; the title and metadata stay. */
  hideOverview: boolean;
  isCurrent?: boolean;
  /** Icons at the end of the title line, such as the watched check. */
  badges?: ReactNode;
  /** A short notice on the date line, such as a damaged-file warning. */
  notice?: ReactNode;
}

/**
 * "S01E02 · Title", with the title cut in its own box and in its own
 * direction, so an English title after an Arabic code keeps its start. The
 * code keeps its width; the title takes what's left and moves to a second line
 * when not even its first letter and "…" fit. pre keeps the space before the
 * title.
 */
export function EpisodeTitleText({
  prefix,
  title,
  "aria-hidden": ariaHidden,
}: {
  prefix: string;
  title?: string;
  "aria-hidden"?: "true";
}) {
  return (
    <span aria-hidden={ariaHidden} className="flex flex-wrap overflow-hidden">
      <span className="max-w-full shrink-0 overflow-hidden text-ellipsis whitespace-pre">
        {prefix}
      </span>
      {title && (
        <span dir="auto" className="bidi-text max-w-max grow basis-[2.5em] truncate">
          {title}
        </span>
      )}
    </span>
  );
}

/**
 * The caption under an episode card's still, the same on the Apple and Android
 * phone apps: "S01E02 · Title", then air date and runtime, then up to three
 * lines of description.
 */
export default function EpisodeCardCaption({
  episode,
  episodeLabels,
  hideOverview,
  isCurrent = false,
  badges,
  notice,
}: EpisodeCardCaptionProps) {
  useAppLanguage();
  const { prefix, title } = episodeCardTitleParts(episode, episodeLabels);
  const metadata = episodeCardMetadata(episode, episodeLabels);
  const isRange = episodeRangeCount(episode) > 1;
  const overview = hideOverview ? "" : (episode.overview?.trim() ?? "");
  const showsTranslationLabel =
    overview !== "" && hasMachineTranslation(episode.machine_translated_fields);
  const overviewRef = useClampCut<HTMLParagraphElement>(overview);

  return (
    <div className="mt-2 space-y-1">
      <div className="flex items-center gap-2">
        <p
          className={cn(
            "min-w-0 flex-1 text-sm font-semibold",
            isCurrent ? "text-primary" : "text-foreground",
          )}
        >
          <EpisodeTitleText prefix={prefix} title={title} aria-hidden="true" />
          <span className="sr-only">{episodeCardSpokenTitle(episode, episodeLabels)}</span>
        </p>
        {badges && <span className="flex shrink-0 items-center gap-2">{badges}</span>}
      </div>
      {(metadata || notice || showsTranslationLabel || isRange) && (
        <div className="text-muted-foreground flex items-center gap-2 text-xs">
          <EpisodeRangeBadge episode={episode} />
          {metadata && <span className="min-w-0 truncate">{metadata}</span>}
          {notice && <span className="shrink-0">{notice}</span>}
          {showsTranslationLabel && <MachineTranslatedLabel compact />}
        </div>
      )}
      {overview && (
        // Three lines are reserved, as on the Apple card, so short descriptions
        // keep the row's cards the same height.
        <p
          ref={overviewRef}
          dir="auto"
          className="bidi-text text-muted-foreground line-clamp-3 min-h-[3lh] text-xs leading-relaxed"
        >
          {overview}
        </p>
      )}
    </div>
  );
}
