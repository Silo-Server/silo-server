import { useState } from "react";

import { useT } from "@/i18n";

/** How many titles the wall holds. */
export const POSTERS = 14;

interface WallTitle {
  content_id: string;
  title: string;
  year?: number;
  poster_url?: string;
}

/**
 * What Silo has found so far. Titles come seconds into a scan and posters up
 * to a minute later, so a title shows by name until its poster is drawn. Each
 * keeps its place, so a poster fills in over its own name.
 */
export function PosterWall({ items, arriving }: { items: WallTitle[]; arriving: boolean }) {
  const t = useT();
  // Empty tiles are for titles still to come. Once done, they'd look broken.
  const empty = arriving ? POSTERS - items.length : 0;
  if (items.length + empty === 0) return null;
  return (
    <div className="setup-posters" data-arriving={arriving || undefined}>
      {items.map((item) => (
        <Tile key={item.content_id} item={item} />
      ))}
      {Array.from({ length: empty }, (_, index) => (
        <div key={index} className="setup-poster" />
      ))}
      {items.length === 0 ? (
        <p className="setup-posters-note" role="status">
          {t("web.setup.ready.looking")}
        </p>
      ) : null}
    </div>
  );
}

function Tile({ item }: { item: WallTitle }) {
  // The address is signed anew on every read. The first one is kept, or a slow
  // poster would start over each time, until it turns out not to work.
  const [poster, setPoster] = useState(item.poster_url);
  const [state, setState] = useState<"loading" | "drawn" | "failed">("loading");
  if ((!poster || state === "failed") && item.poster_url && item.poster_url !== poster) {
    setPoster(item.poster_url);
    setState("loading");
  }
  return (
    <div className="setup-poster" data-drawn={state === "drawn" || undefined}>
      <p dir="auto" className="align-with-page">
        {item.title}
      </p>
      {item.year ? <span>{item.year}</span> : null}
      {poster && state !== "failed" ? (
        <img
          src={poster}
          alt=""
          onLoad={() => setState("drawn")}
          onError={() => setState("failed")}
        />
      ) : null}
    </div>
  );
}
