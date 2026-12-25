import { codeNumber, useT } from "@/i18n";

import { BulletList, type BulletRow } from "./BulletList";
import { Notice } from "./Notice";
import { ScrollFade } from "./ScrollFade";
import { useWatchCompanionEarlier } from "./useWatchCompanion";

interface EarlierEpisodesProps {
  contentId: string;
  fileId: number;
  /** Returns to the recap. */
  onBack: () => void;
}

/**
 * The episodes before the recap's window, six to a page, from what the server
 * has stored: an episode's events when its subtitles were read, else its
 * description. Paging starts no work and spends nothing. The events are shown
 * in their own language; the recap's translation does not reach them.
 */
export function EarlierEpisodes({ contentId, fileId, onBack }: EarlierEpisodesProps) {
  const t = useT();
  const earlier = useWatchCompanionEarlier({ contentId, fileId });
  const items = (earlier.data?.pages ?? []).flatMap((page) => page.items);
  const numbers = items.map((item) => item.episode.number);
  const first = Math.min(...numbers);
  const last = Math.max(...numbers);

  let body: React.ReactNode;
  if (earlier.isError && items.length === 0) {
    body = <Notice>{t("web.player.companion.previously.earlierFailed")}</Notice>;
  } else if (earlier.isPending) {
    body = <Notice busy>{t("web.player.companion.previously.earlierLoading")}</Notice>;
  } else if (items.length === 0) {
    body = <Notice>{t("web.player.companion.previously.earlierEmpty")}</Notice>;
  } else {
    body = items.map((item) => {
      const rows: BulletRow[] = item.events
        ? item.events.map((event) => ({
            text: event.text,
            episode: item.episode,
            line: event.line,
          }))
        : item.synopsis
          ? [{ text: item.synopsis, episode: item.episode }]
          : [];
      return (
        <section key={item.episode.id}>
          <BulletList bullets={rows} showSeason={false} />
        </section>
      );
    });
  }

  return (
    <>
      <p className="hud-item-secondary px-4 pb-2">
        {items.length === 0
          ? null
          : first === last
            ? t("web.player.companion.previously.earlierScopeEpisode", {
                episode: codeNumber(first),
              })
            : t("web.player.companion.previously.earlierScopeRange", {
                first: codeNumber(first),
                last: codeNumber(last),
              })}
      </p>
      <ScrollFade className="min-h-0 flex-1">
        {body}
        {/* A later page that failed keeps the rows; the button asks for it again. */}
        {earlier.isError && items.length > 0 ? (
          <Notice>{t("web.player.companion.previously.earlierFailed")}</Notice>
        ) : null}
        {earlier.hasNextPage ? (
          <button
            type="button"
            className="hud-item font-semibold"
            disabled={earlier.isFetchingNextPage}
            onClick={() => void earlier.fetchNextPage()}
          >
            {t("web.player.companion.previously.earlierButton")}
          </button>
        ) : null}
      </ScrollFade>
      <div className="border-t border-white/10 px-4 pt-2 pb-1">
        <button type="button" className="hud-item-secondary min-h-6 underline" onClick={onBack}>
          {t("web.player.companion.previously.backToRecap")}
        </button>
      </div>
    </>
  );
}
