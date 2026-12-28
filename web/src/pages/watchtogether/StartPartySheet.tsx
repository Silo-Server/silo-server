import { usePartyUpgrades } from "@/components/watchtogether/usePartyUpgrades";
import { captureRoomCreationDraft } from "@/api/v2/watchTogetherCreate";
import { getSeasonDisplayTitle, seasonDisplayName } from "@/lib/seasonLabels";
import { episodeAirDateLabel, episodeName, episodeSubtitle } from "@/lib/episodeCardLabels";
import { updateRoomPolicy } from "@/api/v2/watchTogetherPolicy";
import { stageRoomItem } from "@/api/v2/watchTogetherStage";
import { useCallback, useEffect, useMemo, useState } from "react";
import { toast } from "sonner";
import { isCapturedProfileAuthorityActive, StaleApiRequestContextError } from "@/api/client";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Switch } from "@/components/ui/switch";
import { useOptionalAuth } from "@/hooks/useAuth";
import { usePublicServerURL } from "@/hooks/queries/serverConnections";
import { useSettingValue } from "@/hooks/queries/settingValues";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import { useSeasonEpisodes, useSeasons } from "@/hooks/queries/episodes";
import { useT, type MessageKey } from "@/i18n";
import EpisodeRangeBadge from "@/components/EpisodeRangeBadge";
import { formatEpisodeNumberRange } from "@/lib/episodeRange";
import {
  buildWatchTogetherInviteUrls,
  createWatchTogetherRoom,
  watchTogetherInviteAddresses,
  type WatchTogetherSelectionMode,
} from "@/lib/watchTogether";
import { copyWatchTogetherInvite } from "@/lib/watchTogetherActions";
import { decodeThumbhash } from "@/lib/thumbhash";
import { SETTING_KEYS } from "@/lib/settingsContract";
import type { EpisodeListItem, ItemDetail } from "@/api/types";
import { rememberRecentRoom } from "./hooks/useRecentRooms";

/** What the sheet will stage: a movie or one episode. */
export interface StartPartyTarget {
  content_id: string;
  /** As stored: the party gets it, so it stays out of the host's language. */
  title: string;
  /** Lets the sheet name an untitled episode in the app's language. */
  episode_number?: number | null;
  subtitle?: string;
  poster_url?: string;
  poster_thumbhash?: string;
  library_id?: number;
}

export interface StartPartySheetProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** The page's item: the movie, or the series/season/episode the target belongs to. */
  item: ItemDetail;
  /**
   * The concrete item to stage unless the host picks another episode; for a
   * series this is the next-up episode when known. The sheet follows it while
   * open, so a default that advances is the one staged.
   */
  defaultTarget: StartPartyTarget | null;
  /** The default target is still loading; Create waits for it unless the host picks one. */
  targetLoading?: boolean;
  /** The series to drill into when the user wants a different episode. */
  seriesId?: string;
  initialSeasonNumber?: number;
}

const modeOptions: {
  value: WatchTogetherSelectionMode;
  title: MessageKey;
  /** The caption with a title chosen, and with none yet. */
  caption: { target: MessageKey; empty: MessageKey };
}[] = [
  {
    value: "host_pick",
    title: "web.watchTogether.common.hostPicks",
    caption: {
      target: "web.watchTogether.startSheet.hostPickCaptionTarget",
      empty: "web.watchTogether.startSheet.hostPickCaptionEmpty",
    },
  },
  {
    value: "vote",
    title: "watchParty.options.everyoneVotes",
    caption: {
      target: "web.watchTogether.startSheet.voteCaptionTarget",
      empty: "web.watchTogether.startSheet.voteCaptionEmpty",
    },
  },
];

function EpisodeChooser({
  seriesId,
  initialSeasonNumber,
  episodeLabels,
  onPick,
  onCancel,
}: {
  seriesId: string;
  initialSeasonNumber?: number;
  /** The series' episode labels: "air_date" names each game by its date. */
  episodeLabels?: string;
  onPick: (episode: EpisodeListItem, seasonNumber: number) => void;
  onCancel: () => void;
}) {
  const t = useT();
  const seasons = useSeasons(seriesId);
  const seasonList = useMemo(() => seasons.data?.seasons ?? [], [seasons.data?.seasons]);
  const [season, setSeason] = useState<number | null>(initialSeasonNumber ?? null);
  useEffect(() => {
    if (season === null && seasonList.length > 0) {
      setSeason((seasonList.find((s) => !s.is_specials) ?? seasonList[0]!).season_number);
    }
  }, [season, seasonList]);
  const episodes = useSeasonEpisodes(season === null ? undefined : seriesId, season ?? -1);
  const playable = (episodes.data?.episodes ?? []).filter((e) => e.files.length > 0);
  return (
    <div className="surface-panel-subtle flex flex-col gap-3 rounded-xl p-3">
      <div className="flex flex-wrap gap-1.5">
        {seasonList.map((s) => (
          <button
            key={s.season_number}
            type="button"
            onClick={() => setSeason(s.season_number)}
            aria-pressed={season === s.season_number}
            className={`rounded-full px-3 py-1 text-xs font-medium ${
              season === s.season_number
                ? "bg-foreground text-background"
                : "bg-surface-raised text-muted-foreground hover:text-foreground"
            }`}
          >
            {getSeasonDisplayTitle(s)}
          </button>
        ))}
      </div>
      <ul className="overlay-scroll flex max-h-64 flex-col gap-0.5 overflow-y-auto">
        {playable.map((episode) => {
          const airDateLabel = episodeAirDateLabel(episodeLabels, episode.air_date);
          return (
            <li key={episode.content_id}>
              <button
                type="button"
                onClick={() => onPick(episode, season ?? episode.season_number)}
                className="flex w-full items-center gap-3 rounded-lg px-2 py-2 text-start hover:bg-white/[0.04]"
              >
                <span
                  className={`text-muted-foreground shrink-0 text-xs font-semibold whitespace-nowrap tabular-nums ${airDateLabel ? "" : "min-w-7"}`}
                >
                  {airDateLabel ??
                    t("web.watchTogether.common.episodeNumber", {
                      number: formatEpisodeNumberRange(episode),
                    })}
                </span>
                <span className="min-w-0 flex-1 truncate text-sm">
                  {episodeName(t, episode.episode_number, episode.title)}
                </span>
                <EpisodeRangeBadge episode={episode} />
                {episode.user_data?.played ? (
                  <span className="text-muted-foreground text-[0.6875rem]">
                    {t("web.watchTogether.startSheet.watched")}
                  </span>
                ) : null}
              </button>
            </li>
          );
        })}
        {!episodes.isLoading && playable.length === 0 ? (
          <li className="text-muted-foreground px-2 py-4 text-center text-sm">
            {t("web.watchTogether.startSheet.noEpisodes")}
          </li>
        ) : null}
      </ul>
      <Button type="button" variant="ghost" size="sm" onClick={onCancel} className="self-start">
        {t("web.watchTogether.startSheet.keepPick")}
      </Button>
    </div>
  );
}

/**
 * "Start a party with this" from a title's page. One click creates the room,
 * applies the playback policy, stages the item, copies the invite and lands in
 * the room. Every step runs under the authority captured at the click; a
 * replaced profile aborts silently rather than finishing in the wrong session.
 */
export function StartPartySheet({
  open,
  onOpenChange,
  item,
  defaultTarget,
  targetLoading = false,
  seriesId,
  initialSeasonNumber,
}: StartPartySheetProps) {
  const t = useT();
  const navigate = useViewTransitionNavigate();
  const auth = useOptionalAuth();
  const [mode, setMode] = useState<WatchTogetherSelectionMode>("host_pick");
  const savedPolicy = useSettingValue<string>(SETTING_KEYS.WATCH_PARTY_GUEST_CONTROL_POLICY, {
    enabled: open,
  });
  const { data: publicUrl, isLoading: publicUrlLoading } = usePublicServerURL({ enabled: open });
  // Leave the saved profile choice intact until the host chooses a new grant.
  const upgrades = usePartyUpgrades(open);
  const [guestChoice, setGuestChoice] = useState<"everyone" | "limited" | "host" | null>(null);
  const guestsCanPauseChoice = guestChoice === null ? null : guestChoice !== "host";
  const guestsCanPause = guestsCanPauseChoice ?? savedPolicy.value === "guest_play_pause";
  const refetchSavedPolicy = savedPolicy.refetch;
  // Only an episode the host picks here is stored, and only for this opening
  // and item. Otherwise the sheet stages the page's current default, which
  // can arrive after the sheet opens or advance while it is open.
  const [picked, setPicked] = useState<StartPartyTarget | null>(null);
  const [choosing, setChoosing] = useState(false);
  const [busy, setBusy] = useState(false);
  // Reset during render, not in an effect, so a pick from the previous opening
  // or item never renders or satisfies the Create gate.
  const [scope, setScope] = useState({ open, itemId: item.content_id });
  if (scope.open !== open || scope.itemId !== item.content_id) {
    const opening = open && !scope.open;
    setScope({ open, itemId: item.content_id });
    if (open) {
      setPicked(null);
      setChoosing(false);
      // A create still in flight keeps Create locked until it settles; only a
      // fresh opening starts idle.
      if (opening) {
        setGuestChoice(null);
        setBusy(false);
      }
    }
  }
  const target = picked ?? defaultTarget;
  const targetName = episodeName(t, target?.episode_number, target?.title);
  useEffect(() => {
    if (open) {
      // Refresh the displayed preference without clearing an explicit choice.
      void refetchSavedPolicy({ cancelRefetch: false });
    }
  }, [open, refetchSavedPolicy]);

  const thumbhash = target?.poster_thumbhash
    ? decodeThumbhash(target.poster_thumbhash)
    : item.poster_thumbhash
      ? decodeThumbhash(item.poster_thumbhash)
      : "";
  const posterUrl = target?.poster_url ?? item.poster_url;
  const seasonLabel =
    item.type === "season" && item.season_number != null
      ? seasonDisplayName(item.is_specials ? 0 : item.season_number)
      : undefined;

  const create = useCallback(async () => {
    const draft = captureRoomCreationDraft(mode);
    const authority = draft.authority;
    const active = () => !!authority && isCapturedProfileAuthorityActive(authority);
    if (!active()) return;
    setBusy(true);
    try {
      const created = await createWatchTogetherRoom(draft);
      if (!active() || !created.room_access_token) return;
      const roomId = created.room.room_id;
      // An untouched sheet inherits the server's current profile choice.
      // The older profile enum cannot distinguish a pause grant from full controls.
      const policy = guestsCanPause ? "guest_play_pause" : "host_only";
      const seek = guestChoice === "everyone";
      const inherit =
        guestChoice === null &&
        (upgrades || !savedPolicy.isSuccess || created.room.guest_control_policy === policy);
      if (inherit) {
        if (upgrades || created.room.guest_control_policy !== policy) {
          toast.info(
            created.room.guest_control_policy !== "guest_play_pause"
              ? t("web.watchTogether.startSheet.policyHostOnly")
              : created.room.guests_can_seek
                ? t("watchParty.next.sharedControls")
                : t("watchParty.next.legacy"),
          );
        }
      } else {
        const notApplied = () =>
          toast.error(
            guestsCanPause
              ? t("web.watchTogether.startSheet.policyFailed")
              : t("web.watchTogether.startSheet.policyHostOnlyFailed"),
          );
        const updated = await updateRoomPolicy(roomId, policy, authority!, seek).catch(
          (error: unknown) => {
            if (error instanceof StaleApiRequestContextError) throw error;
            notApplied();
            return null;
          },
        );
        if (updated && updated.room.guest_control_policy !== policy) notApplied();
        else if (updated && seek && !updated.room.guests_can_seek)
          toast.error(t("web.watchTogether.actions.genericFailed"));
        if (!active()) return;
      }
      if (target && mode === "host_pick") {
        await stageRoomItem(
          roomId,
          { content_id: target.content_id, library_id: target.library_id },
          authority!,
        ).catch((error: unknown) => {
          if (error instanceof StaleApiRequestContextError) throw error;
          toast.error(t("web.watchTogether.startSheet.stageFailed"));
        });
        if (!active()) return;
      }
      if (auth?.user && auth.profile) {
        rememberRecentRoom({
          room: created.room,
          token: created.room_access_token,
          userId: auth.user.id,
          profileId: auth.profile.id,
          title: target ? [target.title, target.subtitle].filter(Boolean).join(" · ") : undefined,
        });
      }
      // The first link is copied unasked, so say which address it is on when
      // the room offers another.
      const links = buildWatchTogetherInviteUrls(created.room.invite_path, publicUrl);
      await copyWatchTogetherInvite(
        links[0],
        created.room.code,
        links.length > 1 ? watchTogetherInviteAddresses(links)[0] : undefined,
      );
      if (!active()) return;
      const href = `/rooms/${encodeURIComponent(roomId)}?room_token=${encodeURIComponent(created.room_access_token)}`;
      // In vote mode the item becomes the first suggestion from inside the
      // room, where the suggestion draft has the room proof it needs.
      navigate(href, {
        replace: false,
        state:
          target && mode === "vote"
            ? {
                suggestFirst: {
                  content_id: target.content_id,
                  content_type: item.type === "movie" ? "movie" : "episode",
                  title: target.title,
                  subtitle: target.subtitle ?? "",
                  poster_url: target.poster_url ?? "",
                },
              }
            : undefined,
      });
      onOpenChange(false);
    } catch (error) {
      if (error instanceof StaleApiRequestContextError) return;
      if (active())
        toast.error(
          error instanceof Error ? error.message : t("web.watchTogether.startSheet.createFailed"),
        );
    } finally {
      setBusy(false);
    }
  }, [
    auth?.profile,
    auth?.user,
    guestsCanPause,
    guestChoice,
    upgrades,
    savedPolicy.isSuccess,
    mode,
    navigate,
    onOpenChange,
    t,
    target,
  ]);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="flex max-w-md flex-col gap-4">
        <DialogHeader>
          <p className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
            {t("web.watchTogether.startSheet.eyebrow")}
          </p>
          <DialogTitle>{t("web.watchTogether.startSheet.title")}</DialogTitle>
          <DialogDescription className="sr-only">
            {t("web.watchTogether.startSheet.description")}
          </DialogDescription>
        </DialogHeader>

        <div className="flex items-center gap-3">
          <div
            className="media-card-image aspect-[2/3] w-14 shrink-0 overflow-hidden"
            style={
              thumbhash
                ? { backgroundImage: `url(${thumbhash})`, backgroundSize: "cover" }
                : undefined
            }
          >
            {posterUrl ? (
              <img src={posterUrl} alt="" className="h-full w-full object-cover" />
            ) : null}
          </div>
          <div className="min-w-0">
            <div className="truncate font-semibold">
              {item.type === "season"
                ? item.series_title || seasonLabel
                : episodeName(t, item.episode_number, item.title)}
            </div>
            <div className="text-muted-foreground truncate text-xs">
              {item.type === "series"
                ? item.season_count
                  ? t("web.watchTogether.startSheet.seriesSeasons", {
                      count: item.season_count,
                      count_text: item.season_count,
                    })
                  : t("web.watchTogether.common.series")
                : item.type === "season"
                  ? item.series_title && seasonLabel
                  : item.year
                    ? String(item.year)
                    : ""}
            </div>
          </div>
        </div>

        {seriesId ? (
          choosing ? (
            <EpisodeChooser
              seriesId={seriesId}
              initialSeasonNumber={initialSeasonNumber}
              episodeLabels={item.episode_labels}
              onPick={(episode, seasonNumber) => {
                setPicked({
                  content_id: episode.content_id,
                  title: episode.title,
                  episode_number: episode.episode_number,
                  subtitle: episodeSubtitle(
                    item.episode_labels,
                    episode.air_date,
                    seasonNumber,
                    episode.episode_number,
                    episode.episode_number_end,
                  ),
                  poster_url: item.poster_url,
                  poster_thumbhash: item.poster_thumbhash,
                });
                setChoosing(false);
              }}
              onCancel={() => setChoosing(false)}
            />
          ) : (
            <div className="surface-panel-subtle flex items-center gap-3 rounded-xl px-3 py-2.5">
              <div className="min-w-0 flex-1">
                <div className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
                  {t("web.watchTogether.startSheet.episode")}
                </div>
                <div className="truncate text-sm font-medium">
                  {target
                    ? target.subtitle
                      ? t("web.watchTogether.startSheet.episodeWithCode", {
                          code: target.subtitle,
                          title: targetName,
                        })
                      : t("web.watchTogether.startSheet.episodeTitle", { title: targetName })
                    : t("web.watchTogether.startSheet.chooseEpisode")}
                </div>
              </div>
              <Button type="button" variant="ghost" size="sm" onClick={() => setChoosing(true)}>
                {target
                  ? t("web.watchTogether.common.change")
                  : t("web.watchTogether.startSheet.choose")}
              </Button>
            </div>
          )
        ) : null}

        <div
          role="radiogroup"
          aria-label={t("web.watchTogether.startSheet.howToPick")}
          className="flex flex-col gap-2"
        >
          <div className="text-muted-foreground text-[0.6875rem] font-semibold tracking-[0.18em] uppercase">
            {t("web.watchTogether.startSheet.howToPick")}
          </div>
          {modeOptions.map((option) => {
            const selected = mode === option.value;
            return (
              <button
                key={option.value}
                type="button"
                role="radio"
                aria-checked={selected}
                onClick={() => setMode(option.value)}
                className={`rounded-lg border px-3 py-2.5 text-start text-sm transition-colors ${
                  selected
                    ? "border-foreground/50 bg-accent"
                    : "text-muted-foreground hover:bg-muted/60"
                }`}
              >
                <div className="font-medium">{t(option.title)}</div>
                <div className="text-muted-foreground mt-0.5 text-xs">
                  {t(target ? option.caption.target : option.caption.empty)}
                </div>
              </button>
            );
          })}
        </div>

        {upgrades ? (
          <fieldset className="flex flex-col gap-2 text-sm">
            <legend className="mb-2 font-medium">{t("watchParty.next.controls")}</legend>
            {(["profile", "host", "everyone"] as const).map((choice) => (
              <label key={choice} className="flex items-center gap-2">
                <input
                  type="radio"
                  name="party-controls"
                  checked={(guestChoice ?? "profile") === choice}
                  onChange={() => setGuestChoice(choice === "profile" ? null : choice)}
                />
                {choice === "profile"
                  ? t("web.settings.library.profileDefault")
                  : choice === "host"
                    ? t("watchParty.next.hostOnly")
                    : t("watchParty.next.sharedControls")}
              </label>
            ))}
          </fieldset>
        ) : (
          <label className="flex items-center justify-between gap-3 text-sm">
            <span>
              <span className="font-medium">{t("web.watchTogether.startSheet.allowPause")}</span>
              <span className="text-muted-foreground block text-xs">
                {t("web.watchTogether.startSheet.allowPauseHint")}
              </span>
            </span>
            <Switch
              checked={guestsCanPause}
              onCheckedChange={(on) => setGuestChoice(on ? "limited" : "host")}
            />
          </label>
        )}

        <Button
          type="button"
          onClick={() => void create()}
          disabled={
            busy ||
            choosing ||
            savedPolicy.isFetching ||
            publicUrlLoading ||
            (targetLoading && !target)
          }
          className="h-11"
        >
          {busy
            ? t("web.watchTogether.startSheet.creating")
            : t("web.watchTogether.startSheet.create")}
        </Button>
        <p className="text-muted-foreground text-center text-xs">
          {t("web.watchTogether.startSheet.footnote")}
        </p>
      </DialogContent>
    </Dialog>
  );
}
