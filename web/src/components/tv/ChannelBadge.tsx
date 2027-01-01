import { useState } from "react";
import type { TVChannel } from "@/api/v2/tv";
import { imageIdentity } from "@/hooks/useImageLoaded";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { channelLogoSrc, isSourceLogo, logoTone, type LogoTone } from "@/lib/tv/channelLogo";
import { cn } from "@/lib/utils";
import { channelMonogram } from "./channelName";
import { useRetriedImage } from "./useRetriedImage";

const SIZE = {
  sm: "size-7 rounded-md text-[0.625rem]",
  md: "size-9 rounded-lg text-xs",
  lg: "size-11 rounded-xl text-sm",
  xl: "size-20 rounded-2xl text-2xl",
} as const;

interface ChannelBadgeProps {
  channel: Pick<TVChannel, "name" | "color" | "logo_url" | "logo_tone">;
  size?: keyof typeof SIZE;
  className?: string;
}

/**
 * The tile a channel is known by: its logo, or a monogram of its name, on the
 * channel's color. It is decoration: every place that shows it names the
 * channel in text beside it.
 *
 * The monogram holds the tile until the logo has loaded, so a logo that
 * arrives late, or never, moves nothing. A logo with transparent ground is
 * set on a plate that suits its art, dark under light art and light under
 * dark, in either theme, unless the channel has a color of its own. The
 * plate is the one the server judged for the logo when it gives one (a
 * stored logo read from storage on another origin, whose pixels the page
 * cannot read), else the one the page judges from the loaded logo.
 */
export function ChannelBadge({ channel, size = "md", className }: ChannelBadgeProps) {
  const color = knownChannelColor(channel.color);
  const url = channel.logo_url ?? "";
  // A logo URL is signed again every few minutes; the failure belongs to the image.
  const identity = url ? imageIdentity(url) : "";
  const [loaded, setLoaded] = useState("");
  const [tone, setTone] = useState<{ identity: string; tone: LogoTone | null }>();
  const logo = useRetriedImage(identity, isSourceLogo(url));
  const shown = logo.usable && loaded === identity;
  const src = channelLogoSrc(url, logo.retried);

  const plate = !color && shown && tone?.identity === identity ? tone.tone : null;
  return (
    <span
      aria-hidden="true"
      data-channel-color={color}
      data-logo-tone={plate ?? undefined}
      className={cn(
        "tv-channel-tile relative inline-flex shrink-0 items-center justify-center overflow-hidden leading-none font-bold tracking-tight select-none",
        SIZE[size],
        className,
      )}
    >
      {shown ? null : channelMonogram(channel.name)}
      {logo.usable && !logo.waiting ? (
        <img
          key={logo.retried}
          src={src}
          alt=""
          loading="lazy"
          decoding="async"
          draggable={false}
          onLoad={(event) => {
            setTone({
              identity,
              tone: channel.logo_tone ?? logoTone(event.currentTarget, identity),
            });
            setLoaded(identity);
          }}
          onError={() => logo.onError(src)}
          className={cn(
            "absolute inset-0 size-full object-contain p-[12%] transition-opacity duration-200 motion-reduce:transition-none",
            shown ? "opacity-100" : "opacity-0",
          )}
        />
      ) : null}
    </span>
  );
}
