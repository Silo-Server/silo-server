import { useContext, useMemo, type RefObject } from "react";
import { createPortal } from "react-dom";
import { PlayerCaptionContext } from "@/player/context/PlayerCaptionContext";

import { computeSubtitleFontSize } from "@/lib/subtitleAppearance";
import type { CaptionScreen } from "@/lib/tv/liveCaptions";
import { useSubtitleAppearance } from "@/player/hooks/useSubtitleAppearance";
import { useSubtitleLayout } from "@/player/hooks/useSubtitleLayout";

/**
 * A live channel's closed captions, drawn in the profile's subtitle
 * appearance: its font, size, color, background and edge, at the place it
 * puts subtitles, scaled with the player as a library title's are.
 *
 * The rows stand as they do on the caption screen: top to bottom in the
 * order they are read, each starting as far in as it was sent, so roll-up
 * captions roll and a second speaker's line stays set in. They are one
 * block, centered under the picture, never one line centered over another.
 */
export function LiveCaptions(props: CaptionsProps) {
  // Nothing is read of the profile's appearance until there is a caption to draw.
  const target = useContext(PlayerCaptionContext);
  if (!props.screen.rows.length) return null;
  return target ? (
    createPortal(
      <span dir="auto">{props.screen.rows.map((row) => row.text).join("\n")}</span>,
      target,
    )
  ) : (
    <CaptionRows {...props} />
  );
}

interface CaptionsProps {
  screen: CaptionScreen;
  containerRef: RefObject<HTMLElement | null>;
  videoRef: RefObject<HTMLVideoElement | null>;
  /** The controls are up: captions at the foot stand clear of them. */
  lifted: boolean;
}

function CaptionRows({ screen, containerRef, videoRef, lifted }: CaptionsProps) {
  const { settings, containerStyle, cueStyle } = useSubtitleAppearance();
  // Captions the broadcaster put at the top of the picture stay there.
  const position = screen.anchor === "top" ? "top" : settings.position;
  const { positionStyle, fontScale } = useSubtitleLayout(containerRef, videoRef, position);
  const rowStyle = useMemo(
    () => ({
      ...cueStyle,
      fontSize: computeSubtitleFontSize(settings.fontSize, fontScale),
      // The spaces inside a caption row are part of how it was set.
      whiteSpace: "pre-wrap" as const,
    }),
    [cueStyle, fontScale, settings.fontSize],
  );
  return (
    <div
      data-testid="live-captions"
      data-anchor={position}
      className="pointer-events-none absolute inset-x-0 z-[5] flex justify-center px-[5%]"
      style={{
        ...containerStyle,
        ...positionStyle,
        // The player measures its bottom controls (LivePlayer).
        ...(lifted && position !== "top"
          ? { bottom: `max(${positionStyle.bottom}, var(--live-hud-height, 6.5rem))` }
          : undefined),
        transition: "bottom 200ms ease",
      }}
    >
      {/* Left to right, as captions are sent, whatever the page's direction. */}
      <div dir="ltr" className="flex max-w-full flex-col items-start gap-px">
        {screen.rows.map((row) => (
          <span
            key={row.key}
            className="inline-block rounded px-3 py-0.5 text-start leading-snug"
            style={{ ...rowStyle, marginInlineStart: row.indent ? `${row.indent}ch` : undefined }}
          >
            {row.text}
          </span>
        ))}
      </div>
    </div>
  );
}
