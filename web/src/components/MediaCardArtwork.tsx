import { useState, type ReactNode } from "react";
import DefaultArtwork from "@/components/DefaultArtwork";
import { useImageLoaded } from "@/hooks/useImageLoaded";
import { decodeThumbhash } from "@/lib/thumbhash";
import { cn } from "@/lib/utils";

// Caption typography shared by poster cards, so a library title and a title
// known only from TMDB read the same under their artwork. A title with
// MEDIA_CARD_TITLE_CLASS also takes dir="auto" (see `.bidi-text` in app.css).
export const MEDIA_CARD_CAPTION_CLASS = "px-1 pt-3";
export const MEDIA_CARD_TITLE_CLASS =
  "bidi-text block truncate text-[0.875rem] font-semibold tracking-tight hover:underline";
export const MEDIA_CARD_META_CLASS =
  "text-muted-foreground mt-1 block truncate text-[0.6875rem] font-medium tracking-[0.14em] uppercase hover:underline";

// The centred hover action on a poster card: Play on library titles, Request
// on titles outside the library. media-card-play-trigger owns the hover/focus
// reveal so every card surface shares one rule (app.css), gated on the
// observed pointer (lib/pointerCapability.ts).
export const MEDIA_CARD_CENTER_ACTION_CLASS =
  "media-card-play-trigger bg-primary text-primary-foreground absolute top-1/2 left-1/2 z-10 flex -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full shadow-lg transition-all duration-200 hover:scale-110 hover:shadow-xl hover:brightness-110 active:scale-95";

/**
 * Match-status pill anchored to a poster's top-left corner (Ambiguous,
 * Unmatched, Scanning). Scales inset, padding, and tracking down on narrow
 * cards via a container query so English status labels fit on standard
 * 3-column phone (down to 360px) and 8-column desktop grids, while truncating
 * inside the poster on narrower cards, longer locales, or larger text sizes.
 */
export function PosterStatusBadge({
  children,
  className,
}: {
  children: ReactNode;
  className?: string;
}) {
  return (
    <div className="@container/poster-status pointer-events-none absolute inset-0">
      <span
        className={cn(
          // eslint-disable-next-line silo/no-physical-direction -- on the poster artwork, which doesn't mirror; matches CardOverlays and CardWatchStatus
          "absolute top-1.5 left-1.5 max-w-[calc(100%-0.75rem)] truncate rounded-full border px-1 py-0.5 text-[0.625rem] leading-tight font-semibold tracking-normal uppercase @[7.5rem]/poster-status:top-2.5 @[7.5rem]/poster-status:left-2.5 @[7.5rem]/poster-status:max-w-[calc(100%-1.25rem)] @[7.5rem]/poster-status:px-2 @[7.5rem]/poster-status:tracking-wide",
          className,
        )}
      >
        {children}
      </span>
    </div>
  );
}

// Library grid cards fade into the theme background; row cards and TMDB
// titles use a black scrim. A cover shown on its own, with nothing drawn over
// it, takes none.
const SCRIM_CLASS = {
  none: "",
  background:
    "from-background/70 pointer-events-none absolute inset-x-0 bottom-0 h-24 bg-gradient-to-t to-transparent opacity-90",
  black:
    "pointer-events-none absolute inset-x-0 bottom-0 h-24 bg-gradient-to-t from-black/55 to-transparent opacity-90",
} as const;

interface MediaCardArtworkProps {
  src?: string | null;
  alt: string;
  /** The item's type, which picks the mark on the default artwork. */
  mediaType?: string | null;
  thumbhash?: string | null;
  square?: boolean;
  lazy?: boolean;
  /**
   * On screen at first paint (the first Home row): load eagerly at high fetch
   * priority and show the image as it arrives instead of fading it in.
   */
  priority?: boolean;
  scrim?: keyof typeof SCRIM_CLASS;
  /** Recedes the artwork, for titles the viewer can't act on. */
  dim?: boolean;
  /** Overlays drawn inside the rounded artwork box. */
  children?: ReactNode;
}

/**
 * The artwork box of a poster card: rounded frame, thumbhash placeholder,
 * fade-in on load, the default artwork for a missing or failed poster, and the
 * bottom scrim. A failed poster with a thumbhash keeps the thumbhash.
 */
export default function MediaCardArtwork({
  src,
  alt,
  mediaType,
  thumbhash,
  square = false,
  lazy = false,
  priority = false,
  scrim = "black",
  dim = false,
  children,
}: MediaCardArtworkProps) {
  const { loaded, onLoad, onError } = useImageLoaded(src);
  const thumbhashUrl = thumbhash ? decodeThumbhash(thumbhash) : "";
  const [failedSrc, setFailedSrc] = useState<string | null>(null);
  const showImage = Boolean(src) && failedSrc !== src;
  const dimClass = dim ? "brightness-[0.85] saturate-[0.8]" : "";

  return (
    <div
      className={`media-card-image relative ${square ? "aspect-square" : "aspect-[2/3]"}`}
      style={
        thumbhashUrl
          ? {
              backgroundImage: `url(${thumbhashUrl})`,
              backgroundSize: "cover",
              backgroundPosition: "center",
            }
          : undefined
      }
    >
      {showImage ? (
        <img
          src={src!}
          alt={alt}
          className={cn(
            "h-full w-full object-cover",
            priority || loaded ? "opacity-100" : "opacity-0",
            dimClass,
          )}
          loading={priority ? "eager" : lazy ? "lazy" : undefined}
          fetchPriority={priority ? "high" : undefined}
          decoding={priority ? undefined : "async"}
          onLoad={onLoad}
          onError={() => {
            onError();
            setFailedSrc(src ?? null);
          }}
        />
      ) : (
        !thumbhashUrl && <DefaultArtwork mediaType={mediaType} className={dimClass} />
      )}
      {scrim !== "none" && <div className={SCRIM_CLASS[scrim]} />}
      {children}
    </div>
  );
}
