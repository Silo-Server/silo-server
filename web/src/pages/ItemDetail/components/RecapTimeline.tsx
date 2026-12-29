import { useId, useState, type ReactNode } from "react";
import { ChevronDown } from "lucide-react";

import { codeNumber, useT } from "@/i18n";
import { cn } from "@/lib/utils";
import type { RecapBullet, RecappedEpisode } from "@/player/companion/useWatchCompanion";

import { RecapRead } from "./RecapRead";

type Episode = NonNullable<RecapBullet["episode"]>;

interface TimelineEntry {
  episode: Episode;
  /** What the recap says of the episode: one or two sentences, or none. */
  summary: string[];
  /** Everything noted in the episode; absent until it is read. */
  detail?: RecappedEpisode;
}

/** The recap's episodes, oldest first: the ones it cites and the ones it read but left out. */
function timelineEntries(
  bullets: readonly RecapBullet[],
  details: readonly RecappedEpisode[],
): TimelineEntry[] {
  const byId = new Map<string, TimelineEntry>();
  for (const detail of details) {
    byId.set(detail.episode.id, { episode: detail.episode, summary: [], detail });
  }
  for (const { episode, text } of bullets) {
    if (!episode) continue;
    const entry = byId.get(episode.id) ?? { episode, summary: [] };
    entry.summary.push(text);
    byId.set(episode.id, entry);
  }
  return [...byId.values()].sort(
    (a, b) => a.episode.season - b.episode.season || a.episode.number - b.episode.number,
  );
}

function Stop({ current = false, children }: { current?: boolean; children: ReactNode }) {
  return (
    <li
      data-standing={current || undefined}
      className={cn(
        "before:bg-border after:border-muted-foreground/60 after:bg-background relative ps-7 pb-4 before:absolute before:start-[5px] before:top-4 before:-bottom-2 before:w-0.5 after:absolute after:start-0 after:top-2 after:size-3 after:rounded-full after:border-2 last:before:hidden",
        current && "after:border-foreground after:bg-foreground pb-1",
      )}
    >
      {children}
    </li>
  );
}

function EpisodeStop({
  entry,
  onOpen,
}: {
  entry: TimelineEntry;
  onOpen: (detail: RecappedEpisode) => void;
}) {
  const t = useT();
  const detailId = useId();
  const [open, setOpen] = useState(false);
  const { episode, summary, detail } = entry;
  const number = codeNumber(episode.number);
  const plain = t("web.detail.catchMeUp.episode", { episode: number });
  // An unmatched episode is titled "Episode 3" itself, in English whatever the interface's language.
  const titled = episode.title && episode.title !== `Episode ${episode.number}`;
  const heading = titled
    ? t("web.detail.catchMeUp.episodeTitled", { episode: number, title: episode.title ?? "" })
    : plain;
  const sentences = detail?.events ?? (detail?.synopsis ? [{ text: detail.synopsis }] : []);
  const translation = detail?.translation?.state;
  const translating = translation === "ready" ? undefined : translation;
  const text = (
    <span className="min-w-0 flex-1">
      <span className="text-muted-foreground block text-[0.8125rem] font-semibold">{heading}</span>
      {open || summary.length === 0 ? null : (
        <span dir="auto" className="bidi-text mt-0.5 block text-[0.9375rem] leading-snug">
          {summary.join(" ")}
        </span>
      )}
    </span>
  );
  return (
    <Stop>
      {sentences.length === 0 ? (
        text
      ) : (
        <button
          type="button"
          aria-expanded={open}
          aria-controls={detailId}
          onClick={() => {
            if (!open && detail) onOpen(detail);
            setOpen(!open);
          }}
          className="hover:bg-accent focus-visible:ring-ring -mx-2 -my-1 flex w-[calc(100%+1rem)] cursor-pointer items-start gap-3 rounded-lg px-2 py-1 text-start transition-colors outline-none focus-visible:ring-2"
        >
          {text}
          <ChevronDown
            aria-hidden="true"
            className={cn(
              "text-muted-foreground mt-0.5 size-4 shrink-0 transition-transform motion-reduce:transition-none",
              open && "rotate-180",
            )}
          />
        </button>
      )}
      <div id={detailId} hidden={!open} className="pt-1.5">
        {open ? <RecapRead sentences={sentences} /> : null}
        {open && translating ? (
          <p role="status" aria-busy={translating !== "failed"} className="hud-item-secondary pt-1">
            {translating === "failed"
              ? t("web.player.companion.translation.failed")
              : t("web.player.companion.translation.translating")}
          </p>
        ) : null}
      </div>
    </Stop>
  );
}

/**
 * The season up to where the viewer stopped, oldest first: a stop for each earlier episode, which
 * opens into everything noted in it, and `current`, the episode Play resumes, last.
 */
export function RecapTimeline({
  bullets,
  details,
  current,
  onOpen,
}: {
  bullets: readonly RecapBullet[];
  details: readonly RecappedEpisode[];
  current: ReactNode;
  /** Runs when the viewer opens an episode. */
  onOpen: (detail: RecappedEpisode) => void;
}) {
  return (
    <ol className="px-5">
      {timelineEntries(bullets, details).map((entry) => (
        <EpisodeStop key={entry.episode.id} entry={entry} onOpen={onOpen} />
      ))}
      {current ? <Stop current>{current}</Stop> : null}
    </ol>
  );
}
