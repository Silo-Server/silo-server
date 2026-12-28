import { useState } from "react";

import { useT } from "@/i18n";

import { BulletList } from "./BulletList";
import { EarlierEpisodes } from "./EarlierEpisodes";
import { LastSeasonGroup } from "./LastSeasonGroup";
import { RecapArrival } from "./RecapArrival";
import { recapSpan } from "./recapSpan";
import { recapNotice, recapWaiting } from "./recapStatus";
import { ScrollFade } from "./ScrollFade";
import { TranslationRow } from "./TranslationRow";
import { useWatchCompanionRead } from "./useWatchCompanion";

interface PreviouslyTabProps {
  contentId: string;
  fileId: number;
  /** The playback attempt the viewer is playing in; Last season's translation is asked for in its name. */
  attemptId: string | null | undefined;
  /** True once the server refused to write this recap. */
  previouslyRefused: boolean;
  /** True once the server refused to write last season's recap. */
  lastSeasonRefused: boolean;
  /** The player's record of requests sent, for Last season's translation. */
  claim: (request: string) => boolean;
  /** Whether the Last season group is open. The player keeps it, so the start chip can open it. */
  lastSeasonOpen: boolean;
  onLastSeasonOpenChange: (open: boolean) => void;
}

/**
 * "Previously on": the recap of the earlier episodes of this season, with the
 * paged "Earlier episodes" behind it and, on a season's first episode, last
 * season as a closed group. It reads what the server holds and starts no work.
 * A recap translated into the interface language says so, and one tap shows
 * it as written.
 */
export function PreviouslyTab({
  contentId,
  fileId,
  attemptId,
  previouslyRefused,
  lastSeasonRefused,
  claim,
  lastSeasonOpen,
  onLastSeasonOpenChange,
}: PreviouslyTabProps) {
  const t = useT();
  const read = useWatchCompanionRead({ contentId, fileId, openLastSeason: false });
  const [original, setOriginal] = useState(false);
  const originalRead = useWatchCompanionRead({
    contentId,
    fileId,
    openLastSeason: false,
    original: true,
    enabled: original,
  });
  const [paging, setPaging] = useState(false);

  if (paging) {
    return (
      <EarlierEpisodes contentId={contentId} fileId={fileId} onBack={() => setPaging(false)} />
    );
  }

  const data = read.data;
  const translated = data?.previously;
  // The original read answers a moment after the tap; the translation stays until then.
  const previously = original ? (originalRead.data?.previously ?? translated) : translated;
  const span = previously?.state === "ready" ? recapSpan(previously.bullets) : null;
  const lastSeason = data?.last_season;
  // The group is for a season's first episode: the other states say there is no such season.
  const showGroup =
    lastSeason !== undefined && lastSeason.state !== "empty" && lastSeason.state !== "off";

  let scope: string | null = null;
  if (span) {
    scope =
      span.first === span.last
        ? t("web.player.companion.previously.scopeEpisode", {
            season: span.season,
            episode: span.first,
          })
        : t("web.player.companion.previously.scopeRange", {
            season: span.season,
            first: span.first,
            last: span.last,
          });
  }

  const unread = !data && read.isError;
  const waiting = previously ? recapWaiting(previously, previouslyRefused) : !unread;

  let notice: string | null = null;
  if (unread) notice = t("web.player.companion.state.failed");
  else if (previously) notice = recapNotice(t, previously, "previously", previouslyRefused);

  const ready = previously?.state === "ready";
  // The footer stands under any recap on screen: this season's, or last season's opened group.
  const summaryShown = ready || (showGroup && lastSeasonOpen && lastSeason.state === "ready");

  return (
    <>
      <p className={`hud-item-secondary px-4 pb-2 ${waiting ? "hud-wait-scope" : ""}`}>{scope}</p>
      <ScrollFade className="min-h-0 flex-1">
        <RecapArrival
          busy={waiting}
          label={t("web.player.companion.state.preparingPreviously")}
          notice={notice}
        >
          {ready ? <BulletList bullets={previously.bullets ?? []} showSeason={false} /> : null}
        </RecapArrival>
        {data?.earlier_available ? (
          <button type="button" className="hud-item font-semibold" onClick={() => setPaging(true)}>
            {t("web.player.companion.previously.earlierButton")}
          </button>
        ) : null}
        {showGroup ? (
          <LastSeasonGroup
            contentId={contentId}
            fileId={fileId}
            attemptId={attemptId}
            section={lastSeason}
            refused={lastSeasonRefused}
            claim={claim}
            open={lastSeasonOpen}
            onOpenChange={onLastSeasonOpenChange}
          />
        ) : null}
      </ScrollFade>
      {summaryShown ? (
        <div className="hud-appear border-t border-white/10 px-4 pt-2 pb-1">
          {ready ? (
            <TranslationRow
              section={translated}
              asked={original}
              onAsk={setOriginal}
              arrived={originalRead.data?.previously !== undefined}
              read={originalRead}
            />
          ) : null}
          <p className="hud-item-secondary">{t("web.player.companion.footer.previously")}</p>
        </div>
      ) : null}
    </>
  );
}
