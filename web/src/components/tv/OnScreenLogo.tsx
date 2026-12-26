import { useState, type CSSProperties } from "react";

import { logoShift, type OnScreenLogo as Logo } from "@/lib/tv/onScreenLogo";

/**
 * A channel's logo over its picture, drawn here and never in the stream. It
 * fills its parent, and takes no press, focus or place in the accessibility
 * tree: the channel is named elsewhere. A logo that does not load leaves the
 * picture as it is.
 */
export function OnScreenLogo({
  logo,
  url,
  up,
  clockSeconds = 0,
  pictureAspect = 0,
  fills = false,
}: {
  logo: Logo;
  url: string;
  /** Whether it shows now; it fades between the two. */
  up: boolean;
  /** The device's clock, for the small moves that spare the screen. */
  clockSeconds?: number;
  /** The video's width over its height; 0 while unknown, when the logo waits. */
  pictureAspect?: number;
  /** The video is cropped to fill the player: the player's corners are the picture's. */
  fills?: boolean;
}) {
  const [failed, setFailed] = useState<string | null>(null);
  const inPicture = logo.anchor === "picture" && !fills;
  if (failed === url || (inPicture && !(pictureAspect > 0))) return null;
  const [top, left] = [logo.corner.startsWith("top"), logo.corner.endsWith("left")];
  const [x, y] = logoShift(clockSeconds);
  const frame: CSSProperties = inPicture
    ? {
        width: `min(100cqw, ${100 * pictureAspect}cqh)`,
        height: `min(100cqh, ${100 / pictureAspect}cqw)`,
      }
    : { width: "100%", height: "100%" };
  return (
    <div
      aria-hidden="true"
      data-on-screen-logo={up ? "up" : "off"}
      className="[container-type:size] pointer-events-none absolute inset-0 z-[4] flex items-center justify-center overflow-hidden"
    >
      <div className="[container-type:size] relative" style={frame}>
        <img
          src={url}
          alt=""
          draggable={false}
          onError={() => setFailed(url)}
          className="absolute object-contain transition-[opacity,transform] duration-1000 ease-in-out motion-reduce:transition-none"
          style={{
            width: `${logo.width_percent}cqw`,
            maxHeight: `${logo.width_percent}cqw`,
            objectPosition: `${left ? "left" : "right"} ${top ? "top" : "bottom"}`,
            [top ? "top" : "bottom"]: `${logo.margin_y_percent}cqw`,
            [left ? "left" : "right"]: `${logo.margin_x_percent}cqw`,
            opacity: up ? logo.opacity_percent / 100 : 0,
            transform: `translate(${x * 0.2}cqw, ${y * 0.2}cqw)`,
            filter: `${logo.style === "white" ? "brightness(0) invert(1) " : ""}drop-shadow(0 0 0.15cqw rgb(0 0 0 / 0.45))`,
          }}
        />
      </div>
    </div>
  );
}
