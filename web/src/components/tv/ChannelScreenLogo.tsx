import { useEffect, useState, type RefObject } from "react";

import {
  inQuietSpan,
  logoIsUp,
  SHIFT_SECONDS,
  type OnScreenLogo as Logo,
  type QuietSpan,
} from "@/lib/tv/onScreenLogo";
import { OnScreenLogo } from "./OnScreenLogo";

/**
 * The showing a viewer gets for tuning to a channel. The page holds it, since
 * it belongs to the visit to the channel and outlives the player, which is a
 * new one for each program and each retry.
 */
export interface TuneShowing {
  channelId: string;
  /** When it ends, on this device's clock; null until it has begun. */
  endsAtMs: number | null;
}

/** The on-screen logo of the channel being watched: when it is up, and the image. */
export function ChannelScreenLogo({
  logo,
  url,
  position,
  quiet,
  controlsVisible,
  playing,
  tuneShowing,
  channelId,
  pictureAspect,
  fills,
}: {
  logo: Logo;
  url: string;
  position: number;
  quiet: readonly QuietSpan[];
  controlsVisible: boolean;
  playing: boolean;
  tuneShowing: RefObject<TuneShowing>;
  channelId: string;
  pictureAspect: number;
  fills: boolean;
}) {
  const [tuneUp, setTuneUp] = useState(false);
  const [clockMs, setClockMs] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setClockMs(Date.now()), SHIFT_SECONDS * 1000);
    return () => clearInterval(timer);
  }, []);
  const allowed = !controlsVisible && !inQuietSpan(position, quiet);
  // It begins once the logo can be seen: the controls that open with a channel
  // would otherwise use it up.
  const visible = logo.show_on_tune && allowed && playing;
  useEffect(() => {
    if (!visible) return;
    const showing = tuneShowing.current;
    // A player on its way out, after the page went to another channel.
    if (showing.channelId !== channelId) return;
    showing.endsAtMs ??= Date.now() + logo.show_seconds * 1000;
    const left = showing.endsAtMs - Date.now();
    if (left <= 0) return;
    setTuneUp(true);
    const timer = setTimeout(() => setTuneUp(false), left);
    return () => {
      clearTimeout(timer);
      setTuneUp(false);
    };
  }, [visible, channelId, logo.show_seconds, tuneShowing]);

  return (
    <OnScreenLogo
      logo={logo}
      url={url}
      // The controls use the same corners.
      up={!controlsVisible && ((tuneUp && allowed) || logoIsUp(logo, position, quiet))}
      clockSeconds={clockMs / 1000}
      pictureAspect={pictureAspect}
      fills={fills}
    />
  );
}
