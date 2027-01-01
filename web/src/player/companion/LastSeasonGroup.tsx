import { useCallback, useEffect, useId, useState } from "react";

import { useT } from "@/i18n";

import { BulletList, type BulletWording } from "./BulletList";
import { RecapArrival } from "./RecapArrival";
import { recapNotice, recapWaiting } from "./recapStatus";
import { TranslationRow } from "./TranslationRow";
import { useTranslationStart } from "./useTranslationStart";
import { requestRecap, useWatchCompanionRead, type RecapSection } from "./useWatchCompanion";

interface LastSeasonGroupProps {
  contentId: string;
  /** The file playing, or on a title page the version the page will play; a title page that names none reads and asks for the file Play starts. */
  fileId?: number;
  /** True on a title page, which has no playback attempt: it reads and asks for the version it will play. */
  titlePage?: boolean;
  /** The playback attempt the viewer is playing in; the translation is asked for in its name. Absent on a title page. */
  attemptId?: string | null;
  /** Last season as the closed read shows it: its state and the episodes it covers, no bullets. */
  section: RecapSection;
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** Another wording than the player's for the rows, for a surface that names episodes its own way. */
  wording?: BulletWording;
  /** True once the server refused to write it: a last season not started then reads as failed, not as being written. */
  refused?: boolean;
  /** A record of requests sent (`useRequestRecord`) that outlives this group. */
  claim?: (request: string) => boolean;
}

/**
 * The closed group on a season's first episode. Closed, it names the season
 * and how many episodes it recaps and reads nothing of last season; the
 * server sends its bullets only to a read that asks for them with
 * `open=last_season`, which happens only once the viewer opens the group.
 * Only an opened group is translated, so a group nobody opens costs nothing.
 */
export function LastSeasonGroup({
  contentId,
  fileId,
  titlePage = false,
  attemptId,
  section,
  open,
  onOpenChange,
  wording,
  refused,
  claim,
}: LastSeasonGroupProps) {
  const t = useT();
  const bodyId = useId();
  const opened = useWatchCompanionRead({
    contentId,
    fileId,
    titlePage,
    openLastSeason: true,
    enabled: open,
  });
  const [original, setOriginal] = useState(false);
  const originalRead = useWatchCompanionRead({
    contentId,
    fileId,
    titlePage,
    openLastSeason: true,
    original: true,
    enabled: open && original,
  });
  const { refetch } = opened;
  const translate = useCallback(() => {
    if (titlePage) return requestRecap({ contentId, fileId, kind: "last_season" });
    return attemptId && fileId !== undefined
      ? requestRecap({ contentId, fileId, attemptId, kind: "last_season" })
      : Promise.resolve();
  }, [attemptId, contentId, fileId, titlePage]);
  const translationAnswered = useCallback(() => void refetch(), [refetch]);
  const translated = opened.data?.last_season;
  // An opened read that found nothing started is not polled. Once the closed read moves on (the
  // recap was asked for), read it again: it then follows the recap until it is ready.
  const behind = open && translated?.state === "not_started" && section.state !== "not_started";
  useEffect(() => {
    if (behind) void refetch();
  }, [behind, refetch, section.state]);
  let translationKey: string | null = null;
  if (open && titlePage) translationKey = `title:${contentId}:${fileId ?? ""}:last_season`;
  else if (open && attemptId) translationKey = `${attemptId}:${fileId}:last_season`;
  useTranslationStart({
    section: translated,
    key: translationKey,
    send: translate,
    onAnswered: translationAnswered,
    claim,
  });
  const { range } = section;
  // The original read answers a moment after the tap; the translation stays until then.
  const answer = original ? (originalRead.data?.last_season ?? translated) : translated;

  let notice: string | null = null;
  if (opened.isError) notice = t("web.player.companion.state.failed");
  else if (answer) notice = recapNotice(t, answer, "lastSeason", refused);
  let body: React.ReactNode = null;
  if (!opened.isError && answer?.state === "ready") {
    body = (
      <>
        <BulletList bullets={answer.bullets ?? []} showSeason wording={wording} />
        <div className="px-4 pt-1">
          <TranslationRow
            section={translated}
            asked={original}
            onAsk={setOriginal}
            arrived={originalRead.data?.last_season !== undefined}
            read={originalRead}
          />
        </div>
      </>
    );
  }

  return (
    <section className="m-2 rounded-xl border border-[color:var(--companion-edge,rgb(255_255_255/0.15))]">
      <button
        type="button"
        className="hud-item justify-between font-semibold"
        aria-expanded={open}
        aria-controls={bodyId}
        onClick={() => onOpenChange(!open)}
      >
        <span>
          {range
            ? t("web.detail.seasons.numbered", { season: range.season })
            : t("web.player.companion.lastSeason.title")}
        </span>
        {range ? (
          <span className="hud-item-secondary">
            {t(
              open
                ? "web.player.companion.lastSeason.expandedMeta"
                : "web.player.companion.lastSeason.collapsedMeta",
              { count: range.last_episode - range.first_episode + 1 },
            )}
          </span>
        ) : null}
      </button>
      <div id={bodyId} hidden={!open}>
        {open ? (
          <RecapArrival
            busy={!opened.isError && (!answer || recapWaiting(answer, refused))}
            label={t("web.player.companion.state.preparingLastSeason")}
            notice={notice}
          >
            {body}
          </RecapArrival>
        ) : null}
      </div>
    </section>
  );
}
