import type { ReactNode } from "react";
import "@/styles/player-hud.css";
import type { TVChannel } from "@/api/v2/tv";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { channelName } from "@/components/tv/channelName";

/** A full-screen card for the moments a channel has no picture. */
export function ChannelMessage({
  title,
  detail,
  channel,
  busy = false,
  children,
}: {
  title: string;
  detail?: ReactNode;
  channel?: Pick<TVChannel, "name" | "number" | "color" | "logo_url">;
  busy?: boolean;
  children?: ReactNode;
}) {
  return (
    <div className="hud fixed inset-0 z-50 flex items-center justify-center bg-black bg-[radial-gradient(ellipse_at_center,rgb(255_255_255/0.06),transparent_60%)] px-6">
      {children}
      <div
        className={`flex max-h-full w-full max-w-md flex-col overflow-y-auto pb-4 ${children ? "pt-24" : "pt-4"}`}
      >
        <div
          role="status"
          className="hud-card my-auto flex w-full flex-col items-center gap-4 px-6 py-6 text-center"
        >
          {busy ? <span aria-hidden="true" className="hud-spinner size-8 border-2" /> : null}
          {channel ? (
            <p className="flex max-w-full min-w-0 items-center gap-2 text-sm font-semibold text-[var(--hud-ash)]">
              <ChannelBadge channel={channel} size="sm" />
              <span dir="auto" className="truncate">
                {channelName(channel)}
              </span>
            </p>
          ) : null}
          <p className="text-lg font-semibold">{title}</p>
          {detail ? (
            <p className="text-sm leading-relaxed text-[var(--hud-ash)]">{detail}</p>
          ) : null}
        </div>
      </div>
    </div>
  );
}
