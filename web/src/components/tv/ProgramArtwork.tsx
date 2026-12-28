import type { CSSProperties, ReactNode } from "react";
import { Tv } from "lucide-react";
import type { TVChannel, TVProgramSummary } from "@/api/v2/tv";
import { imageIdentity, useImageLoaded } from "@/hooks/useImageLoaded";
import { decodeThumbhash } from "@/lib/thumbhash";
import { CHANNEL_COLORS, knownChannelColor } from "@/lib/tv/channelColor";
import { isProgramImage, programImageSrc, programImageSrcSet } from "@/lib/tv/programImage";
import { cn } from "@/lib/utils";
import { ChannelBadge } from "./ChannelBadge";
import { channelMonogram } from "./channelName";
import { useLogoPalette } from "./useLogoPalette";
import { useRetriedImage } from "./useRetriedImage";

/**
 * A colour of the theme's own for a channel that was given none and has no
 * logo to take one from: always the same one for a name, so a wall of such
 * channels is not one grey.
 */
function placeholderColor(name: string) {
  let hash = 0;
  for (const char of name) hash = (hash * 31 + char.codePointAt(0)!) >>> 0;
  // Slate, the last, is the grey this avoids.
  return CHANNEL_COLORS[hash % (CHANNEL_COLORS.length - 1)];
}

interface ProgramArtworkProps {
  summary: TVProgramSummary | undefined;
  /**
   * The channel the program is on. Where the program has no picture, the box
   * is washed in the channel's color under its logo, or its initials, instead
   * of left grey.
   */
  channel?: Pick<TVChannel, "name" | "color" | "logo_url">;
  /**
   * The programme's own picture from its guide (its `image_url`), drawn where
   * the library has no artwork for the programme, ahead of the channel's logo.
   */
  image?: string;
  /**
   * How wide the box is drawn, as the `sizes` of an image: the browser picks
   * the width of the guide's picture it asks the server for. A box's width,
   * or less where it is only that wide on wide screens.
   */
  sizes?: string;
  className?: string;
  /** Drawn over the artwork, inside its box. */
  children?: ReactNode;
}

/**
 * A program's picture in a 16:9 box: its backdrop, or its poster whole over a
 * blur of itself when it has no backdrop, each over its ThumbHash until the
 * image arrives. The image loads only when the box nears the viewport. It is
 * decoration: the program's title is always in text beside it.
 */
export function ProgramArtwork({
  summary,
  channel,
  image,
  sizes = "20rem",
  className,
  children,
}: ProgramArtworkProps) {
  // A guide's picture is a wide still, drawn as a backdrop is.
  const backdrop = summary?.backdrop_url || (summary?.poster_url ? "" : image) || "";
  const src = backdrop || summary?.poster_url || "";
  const thumbhash = backdrop ? summary?.backdrop_thumbhash : summary?.poster_thumbhash;
  const placeholder = thumbhash ? decodeThumbhash(thumbhash) : "";
  const { loaded, onLoad, onError } = useImageLoaded(src);
  // The guide's picture comes in the widths the server keeps, from the
  // server, which may still be fetching it.
  const guideImage = src === image && isProgramImage(src);
  const picture = useRetriedImage(src ? imageIdentity(src) : "", guideImage);
  const { retried } = picture;
  const showImage = picture.usable && !picture.waiting;
  const ownColor = knownChannelColor(channel?.color);
  // The plate is drawn where there is no picture yet: none, one that
  // failed, or one still on its way, under it, so a box is never an empty
  // grey. The logo's colour is wanted only there, and only without a
  // colour of the channel's own.
  const plate = (!showImage || !loaded) && !placeholder;
  const palette = useLogoPalette(plate && !ownColor ? channel?.logo_url : undefined);
  // The plate takes the channel's colour, else its logo's, else one of the theme's by its name.
  const logoColor = ownColor ? null : (palette?.color ?? null);
  const plateColor =
    ownColor ?? (channel && !channel.logo_url ? placeholderColor(channel.name) : undefined);

  return (
    <div
      className={cn("bg-muted relative overflow-hidden", className)}
      style={
        placeholder
          ? {
              backgroundImage: `url(${placeholder})`,
              backgroundSize: "cover",
              backgroundPosition: "center",
            }
          : undefined
      }
    >
      {!plate ? null : channel ? (
        <span
          aria-hidden="true"
          data-testid="artwork-channel-fallback"
          data-channel-color={plateColor}
          data-plate={channel.logo_url ? "logo" : "initials"}
          // The wash's own property: the tile inside keeps its own ground, so a
          // logo is never drawn on a tile of its own colour.
          style={logoColor ? ({ "--channel-wash": logoColor } as CSSProperties) : undefined}
          className="tv-channel-wash [container-type:inline-size] absolute inset-0 flex items-center justify-center text-[clamp(1rem,22cqw,3.5rem)] leading-none font-extrabold tracking-tight select-none"
        >
          {channel.logo_url ? (
            // The logo, large: the tile sets a dark logo on a light plate and a light one on a dark.
            <ChannelBadge
              channel={channel}
              size="xl"
              className="size-[min(7rem,46cqw)] rounded-[22%] shadow-lg shadow-black/25"
            />
          ) : (
            channelMonogram(channel.name)
          )}
        </span>
      ) : (
        <span className="text-muted-foreground/50 absolute inset-0 flex items-center justify-center">
          <Tv aria-hidden="true" className="h-2/5 max-h-8 w-auto" />
        </span>
      )}
      {showImage ? (
        // Over the plate, faded in once it has loaded.
        <img
          key={retried}
          data-testid="artwork-image"
          src={guideImage ? programImageSrc(src, retried) : src}
          srcSet={guideImage ? programImageSrcSet(src, retried) : undefined}
          sizes={guideImage ? sizes : undefined}
          alt=""
          loading="lazy"
          decoding="async"
          draggable={false}
          onLoad={onLoad}
          onError={(event) => {
            // The URL the browser chose from srcSet is the one it answered.
            const again = picture.onError(
              event.currentTarget.currentSrc || event.currentTarget.src,
            );
            if (!again) onError();
          }}
          className={cn(
            "absolute inset-0 size-full transition-opacity duration-300 motion-reduce:transition-none",
            // A poster stands whole in the wide box, over its own placeholder.
            backdrop ? "object-cover" : "object-contain py-2",
            loaded ? "opacity-100" : "opacity-0",
          )}
        />
      ) : null}
      {children}
    </div>
  );
}
