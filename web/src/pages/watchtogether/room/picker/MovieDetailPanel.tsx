import { useState } from "react";
import { Bookmark, X } from "lucide-react";
import { ClampedText } from "@/components/ClampedText";
import { RatingEntry } from "@/components/ratings/RatingEntry";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import MachineTranslatedLabel from "@/pages/ItemDetail/components/MachineTranslatedLabel";
import { hasMachineTranslation } from "@/pages/ItemDetail/components/machineTranslation";
import { decodeThumbhash } from "@/lib/thumbhash";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { useT, type Translate } from "@/i18n";
import type { ItemMemberState, MemberWatchState } from "@/api/v2/watchTogetherMemberState";
import type { WatchTogetherRoomMember } from "@/lib/watchTogether";
import { MemberAvatar } from "../MemberAvatar";
import { memberKey, memberTints } from "../members";
import type { PickerCard } from "./PickerRow";

function stateLabel(state: MemberWatchState | undefined, t: Translate) {
  if (!state || state.state === "unseen") return t("web.watchTogether.movie.notSeen");
  if (state.state === "watched") return t("watchParty.whoSeen.watched");
  if (state.position_seconds !== undefined && state.duration_seconds) {
    const pct = Math.round((state.position_seconds / state.duration_seconds) * 100);
    return t("web.watchTogether.movie.percentIn", { percent: pct });
  }
  return t("watchParty.whoSeen.inProgress");
}

/**
 * Who in the room has seen this. Reads like a guest list, one line per
 * member, so the host can tell at a glance whether a pick is a rewatch for
 * some and a first viewing for others.
 */
export function MemberWatchList({
  members,
  state,
  loading,
}: {
  members: WatchTogetherRoomMember[];
  state: ItemMemberState | undefined;
  loading: boolean;
}) {
  const t = useT();
  const tints = memberTints(members);
  const byMember = new Map(state?.members.map((s) => [`${s.user_id}:${s.profile_id}`, s]) ?? []);
  const seen = members.filter((m) => byMember.get(memberKey(m))?.state === "watched").length;
  const started = members.filter((m) => {
    const state = byMember.get(memberKey(m))?.state;
    return state === "watched" || state === "in_progress";
  }).length;
  return (
    <section className="flex flex-col gap-2">
      <div className="flex items-baseline justify-between">
        <h4 className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
          {t("watchParty.whoSeen.title")}
        </h4>
        {!loading && members.length > 0 ? (
          <span className="text-muted-foreground text-[0.6875rem]">
            {started === 0
              ? t("web.watchTogether.movie.newForEveryone")
              : seen === members.length
                ? t("web.watchTogether.movie.rewatchForEveryone")
                : seen === 0
                  ? t("web.watchTogether.movie.startedOf", {
                      started: started,
                      total: members.length,
                    })
                  : t("web.watchTogether.movie.seenOf", {
                      seen: seen,
                      total: members.length,
                    })}
          </span>
        ) : null}
      </div>
      <ul className="flex flex-col gap-1.5">
        {members.map((member) => {
          const key = memberKey(member);
          const s = byMember.get(key);
          return (
            <li key={key} className="flex items-center gap-2.5 text-sm">
              <MemberAvatar name={member.display_name} tint={tints.get(key)} size="sm" />
              {/* The outer span takes the free space so the state stays at the end; the
                  name inside is sized to its text so a short one stays on the start side. */}
              <span className="min-w-0 flex-1">
                <span dir="auto" className="block w-fit max-w-full truncate">
                  {member.display_name}
                </span>
              </span>
              {loading ? (
                <Skeleton className="h-3 w-16 rounded" />
              ) : (
                <span className="text-muted-foreground flex items-center gap-1.5 text-xs">
                  {s?.on_watchlist ? (
                    <Bookmark
                      className="size-3"
                      aria-label={t("web.watchTogether.movie.onWatchlist")}
                    />
                  ) : null}
                  {stateLabel(s, t)}
                </span>
              )}
            </li>
          );
        })}
      </ul>
    </section>
  );
}

/**
 * The right pane for a movie: backdrop, poster, the facts that decide a
 * movie night (runtime, rating, genres), the overview, and who has seen it.
 */
export function MovieDetailPanel({
  card,
  members,
  memberState,
  memberStateLoading,
  actionLabel,
  replaces,
  busy,
  onConfirm,
  onClose,
}: {
  card: PickerCard;
  members: WatchTogetherRoomMember[];
  memberState: ItemMemberState | undefined;
  memberStateLoading: boolean;
  actionLabel: string;
  /** Title of what is currently staged, when confirming would replace it. */
  replaces?: string;
  busy: boolean;
  onConfirm: () => void;
  onClose: () => void;
}) {
  const t = useT();
  const detail = useCatalogItemDetail(card.content_id, card.library_id);
  const item = detail.data;
  const [backdropLoaded, setBackdropLoaded] = useState(false);
  const [posterLoaded, setPosterLoaded] = useState(false);
  const posterUrl = item?.poster_url || card.poster_url;
  const thumbhash =
    item?.poster_thumbhash || card.poster_thumbhash
      ? decodeThumbhash(item?.poster_thumbhash || card.poster_thumbhash!)
      : "";
  const meta: string[] = [];
  if (item?.year ?? card.year) meta.push(String(item?.year ?? card.year));
  if (item?.runtime) meta.push(formatRuntimeMinutes(item.runtime));
  if (item?.content_rating) meta.push(item.content_rating);
  const ratings = item?.ratings ?? [];

  return (
    <div className="surface-panel-subtle relative flex min-h-0 flex-1 flex-col overflow-hidden rounded-xl">
      <div className="relative shrink-0">
        {item?.backdrop_url ? (
          <img
            src={item.backdrop_url}
            alt=""
            className={`absolute inset-0 h-full w-full object-cover transition-opacity duration-700 ${
              backdropLoaded ? "opacity-30" : "opacity-0"
            }`}
            onLoad={() => setBackdropLoaded(true)}
          />
        ) : null}
        <div className="from-surface via-surface/85 absolute inset-0 bg-gradient-to-t to-transparent" />
        <div className="relative flex items-end gap-4 p-4 pt-10">
          <div
            className="media-card-image aspect-[2/3] w-20 shrink-0 shadow-lg"
            style={
              thumbhash
                ? { backgroundImage: `url(${thumbhash})`, backgroundSize: "cover" }
                : undefined
            }
          >
            {posterUrl ? (
              <img
                src={posterUrl}
                alt=""
                className={`h-full w-full object-cover transition-opacity duration-300 ${
                  posterLoaded ? "opacity-100" : "opacity-0"
                }`}
                onLoad={() => setPosterLoaded(true)}
              />
            ) : null}
          </div>
          <div className="min-w-0 flex-1 pb-0.5">
            <p className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
              {t("web.watchTogether.movie.eyebrow")}
            </p>
            <ClampedText
              as="h3"
              text={card.title}
              className="line-clamp-2 text-base leading-tight font-semibold"
            />
            {meta.length > 0 ? (
              <p className="text-muted-foreground mt-1 text-xs">{meta.join(" · ")}</p>
            ) : detail.isLoading ? (
              <Skeleton className="mt-1.5 h-3 w-28 rounded" />
            ) : null}
            {item?.genres?.length ? (
              <p className="text-muted-foreground mt-0.5 truncate text-xs">
                {item.genres.slice(0, 3).join(", ")}
              </p>
            ) : null}
          </div>
        </div>
        <Button
          type="button"
          variant="ghost"
          size="icon-sm"
          onClick={onClose}
          aria-label={t("web.watchTogether.movie.close")}
          className="absolute end-2 top-2 bg-black/30 hover:bg-black/50"
        >
          <X className="size-4" />
        </Button>
      </div>

      <div className="overlay-scroll flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto px-4 pb-4">
        {ratings.length > 0 ? (
          <div className="flex flex-wrap gap-1.5">
            {ratings.map((rating) => (
              <RatingEntry
                key={rating.source}
                rating={rating}
                size="sm"
                className="bg-surface-raised text-muted-foreground rounded-full px-2 py-0.5"
              />
            ))}
          </div>
        ) : null}
        {item?.tagline ? (
          <p className="text-muted-foreground text-xs italic">
            {item.tagline}
            {hasMachineTranslation(item.machine_translated_fields, "tagline") && (
              <MachineTranslatedLabel compact className="ms-1.5 align-middle not-italic" />
            )}
          </p>
        ) : null}
        {detail.isLoading ? (
          <div className="flex flex-col gap-1.5">
            <Skeleton className="h-3 w-full rounded" />
            <Skeleton className="h-3 w-11/12 rounded" />
            <Skeleton className="h-3 w-2/3 rounded" />
          </div>
        ) : item?.overview ? (
          <div>
            <ClampedText
              text={item.overview}
              className="text-muted-foreground line-clamp-5 text-sm leading-relaxed"
            />
            {hasMachineTranslation(item.machine_translated_fields) && (
              <MachineTranslatedLabel className="mt-1" />
            )}
          </div>
        ) : null}
        <MemberWatchList members={members} state={memberState} loading={memberStateLoading} />
      </div>

      <div className="border-border/60 flex shrink-0 flex-wrap items-center justify-end gap-2 border-t px-4 py-3">
        {replaces ? (
          <span className="text-muted-foreground me-auto text-xs">
            {t("web.watchTogether.common.replaces", { title: replaces })}
          </span>
        ) : null}
        <Button type="button" variant="ghost" onClick={onClose} disabled={busy}>
          {t("common.cancel")}
        </Button>
        <Button type="button" onClick={onConfirm} disabled={busy}>
          {busy ? t("web.watchTogether.common.working") : actionLabel}
        </Button>
      </div>
    </div>
  );
}
