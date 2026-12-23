import { useId, useState } from "react";
import { formatEpisodeLabel } from "@/lib/episodeCardLabels";
import { formatTime } from "@/player/utils/formatTime";
import { joinList } from "@/lib/appLocale";
import { ChevronRight } from "lucide-react";
import MediaCarousel from "@/components/MediaCarousel";
import { codeNumber, useT, type Translate } from "@/i18n";

import { decodeThumbhash } from "@/lib/thumbhash";
import type { PickerEntry } from "@/api/v2/watchTogetherPicker";
import type { WatchTogetherRoomMember } from "@/lib/watchTogether";
import { MemberAvatar } from "../MemberAvatar";
import { memberTints, type MemberTint } from "../members";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import WatchProgressBar from "@/components/WatchProgressBar";
import { cn } from "@/lib/utils";

/** The subset of a catalog card the picker needs; both search and picker rows fit it. */
export interface PickerCard {
  content_id: string;
  type: string;
  title: string;
  year?: number;
  poster_url?: string;
  poster_thumbhash?: string;
  library_id?: number;
  series_id?: string;
  series_title?: string;
  season_number?: number | null;
  episode_number?: number | null;
  air_date?: string | null;
  position_seconds?: number;
  duration_seconds?: number;
  poster_is_episode_still?: boolean;
  /** A series' episode labels: "air_date" labels its episodes by date. */
  episode_labels?: string;
}

export function PosterTile({
  card,
  caption,
  who,
  tints,
  progress,
  onClick,
  selected,
}: {
  card: PickerCard;
  caption?: string;
  who?: { user_id: number; profile_id: string; display_name: string }[];
  tints?: Map<string, MemberTint>;
  progress?: number;
  onClick: () => void;
  selected?: boolean;
}) {
  const t = useT();
  const [loaded, setLoaded] = useState(false);
  const memberDescriptionId = useId();
  const memberNames = who ? joinList(who.map((member) => member.display_name)) : undefined;
  // A personal or shared episode card can carry an unwatched still.
  const hideStill = card.type === "episode" && card.poster_is_episode_still !== false;
  const title = card.series_title || card.title;
  const thumbhash =
    !hideStill && card.poster_thumbhash ? decodeThumbhash(card.poster_thumbhash) : "";
  const episodeCode =
    card.season_number != null && card.episode_number != null
      ? formatEpisodeLabel({
          ...card,
          season_number: card.season_number,
          episode_number: card.episode_number,
        })
      : undefined;
  const description =
    caption ??
    ([episodeCode, card.position_seconds ? formatTime(card.position_seconds) : null]
      .filter(Boolean)
      .join(" · ") ||
      undefined);
  const tile = (
    <button
      type="button"
      onClick={onClick}
      className="group/tile focus-visible:outline-ring w-28 shrink-0 rounded-lg text-start focus-visible:outline-2 focus-visible:outline-offset-4 sm:w-32"
      aria-label={[title, description].filter(Boolean).join(" · ")}
      aria-describedby={memberNames ? memberDescriptionId : undefined}
    >
      <div
        className={`media-card-image relative aspect-[2/3] transition-all ${
          selected ? "ring-primary ring-offset-background ring-2 ring-offset-2" : ""
        }`}
        style={
          thumbhash ? { backgroundImage: `url(${thumbhash})`, backgroundSize: "cover" } : undefined
        }
      >
        {!hideStill && card.poster_url ? (
          <img
            src={card.poster_url}
            alt=""
            loading="lazy"
            onLoad={() => setLoaded(true)}
            className={`h-full w-full object-cover transition-opacity duration-300 ${loaded ? "opacity-100" : "opacity-0"}`}
          />
        ) : (
          <div className="text-muted-foreground flex h-full items-center justify-center p-2 text-center text-xs">
            {title}
          </div>
        )}
        {card.type === "series" ? (
          <span
            className={cn(
              "glass-subtle absolute end-1.5 flex items-center gap-0.5 rounded-full border border-white/15 px-1.5 py-0.5 text-[0.625rem] font-semibold text-white/90",
              // Sit above the progress bar rather than across it.
              progress !== undefined ? "bottom-4" : "bottom-1.5",
            )}
          >
            {t("web.watchTogether.common.series")} <ChevronRight className="size-2.5" />
          </span>
        ) : null}
        {who && who.length > 0 ? (
          <>
            <span id={memberDescriptionId} className="sr-only">
              {memberNames}
            </span>
            <span
              aria-hidden="true"
              className="absolute start-2 top-2 flex items-center gap-1 rounded-full border border-white/20 bg-zinc-900 p-0.5 shadow-md"
            >
              {who.slice(0, 2).map((member) => (
                <MemberAvatar
                  key={`${member.user_id}:${member.profile_id}`}
                  name={member.display_name}
                  tint={tints?.get(`${member.user_id}:${member.profile_id}`)}
                  solid
                  size="sm"
                />
              ))}
              {who.length > 2 ? (
                <span className="pe-1 text-[0.6875rem] font-semibold text-white">
                  {t("web.watchTogether.picker.moreMembers", { count: who.length - 2 })}
                </span>
              ) : null}
            </span>
          </>
        ) : null}
        {progress !== undefined ? <WatchProgressBar percent={progress * 100} /> : null}
      </div>
      <div className="px-0.5 pt-2">
        <div dir="auto" className="bidi-text truncate text-[0.8125rem] font-semibold">
          {title}
        </div>
        <div className="text-muted-foreground mt-0.5 truncate text-[0.6875rem]">
          {description ??
            (card.year
              ? String(card.year)
              : card.type === "series"
                ? t("web.watchTogether.common.series")
                : t("web.watchTogether.common.movie"))}
        </div>
      </div>
    </button>
  );
  return memberNames ? (
    <TooltipProvider>
      <Tooltip>
        <TooltipTrigger asChild>{tile}</TooltipTrigger>
        <TooltipContent side="bottom" className="max-w-64 break-words">
          {memberNames}
        </TooltipContent>
      </Tooltip>
    </TooltipProvider>
  ) : (
    tile
  );
}

function pickerCaption(entry: PickerEntry, t: Translate) {
  if (entry.next_up) {
    return t("web.watchTogether.common.episodeCode", {
      season: codeNumber(entry.next_up.season_number),
      episode: codeNumber(entry.next_up.episode_number),
    });
  }
  return undefined;
}

function groupProgress(entry: PickerEntry) {
  if (entry.resume_position_seconds && entry.item.duration_seconds)
    return Math.min(1, entry.resume_position_seconds / entry.item.duration_seconds);
  const ratios = entry.members
    .filter((m) => m.position_seconds !== undefined && m.duration_seconds)
    .map((m) => m.position_seconds! / m.duration_seconds!);
  if (ratios.length === 0) return undefined;
  return Math.min(...ratios);
}

/** One picker row: the shared carousel in its compact form, with an optional hint. */
export function PickerRowSection({
  title,
  hint,
  loading,
  children,
}: {
  title: string;
  hint?: string;
  loading?: boolean;
  children: React.ReactNode;
}) {
  const t = useT();
  return (
    <MediaCarousel
      title={title}
      compact
      edgePadding={false}
      loading={loading}
      skeletonCount={5}
      headerActions={
        hint ? (
          <span className="text-muted-foreground text-[0.6875rem]">
            {t("web.watchTogether.picker.rowHint", { hint })}
          </span>
        ) : undefined
      }
    >
      {children}
    </MediaCarousel>
  );
}

export function TogetherRow({
  title,
  hint,
  entries,
  members,
  selectedId,
  onHide,
  hideDisabled,
  onSelect,
}: {
  title: string;
  hint?: string;
  entries: PickerEntry[];
  members: WatchTogetherRoomMember[];
  selectedId?: string;
  onSelect: (entry: PickerEntry) => void;
  onHide?: (entry: PickerEntry) => void;
  hideDisabled?: boolean;
}) {
  const t = useT();
  if (entries.length === 0) return null;
  const tints = memberTints(members);
  return (
    <PickerRowSection title={title} hint={hint}>
      {entries.map((entry) => (
        <div className="flex shrink-0 flex-col items-start" key={entry.item.content_id}>
          <PosterTile
            card={entry.item}
            caption={pickerCaption(entry, t)}
            who={entry.members}
            tints={tints}
            progress={groupProgress(entry)}
            selected={selectedId === entry.item.content_id}
            onClick={() => onSelect(entry)}
          />
          {onHide ? (
            <button
              type="button"
              aria-label={[
                t("watchParty.next.hide"),
                entry.item.series_title ?? entry.item.title,
              ].join(" · ")}
              disabled={hideDisabled}
              onClick={() => onHide(entry)}
              className="text-muted-foreground hover:text-foreground flex min-h-9 items-center text-xs underline underline-offset-2"
            >
              {t("watchParty.next.hide")}
            </button>
          ) : null}
        </div>
      ))}
    </PickerRowSection>
  );
}
