import type { ComponentProps } from "react";
import { Star } from "lucide-react";
import type { TVChannel } from "@/api/v2/tv";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { channelName } from "./channelName";

interface FavoriteToggleProps extends Omit<
  ComponentProps<"button">,
  "type" | "onClick" | "children" | "aria-pressed" | "aria-label" | "title"
> {
  channel: Pick<TVChannel, "name" | "number" | "favorite">;
  onToggle: () => void;
}

/** The star that marks a channel as the profile's favorite, as a pressed-or-not button. */
export function FavoriteToggle({ channel, onToggle, className, ...rest }: FavoriteToggleProps) {
  const t = useT();
  const label = t(
    channel.favorite ? "web.tv.channel.removeFavorite" : "web.tv.channel.addFavorite",
    { channel: channelName(channel) },
  );
  return (
    <button
      {...rest}
      type="button"
      aria-pressed={channel.favorite}
      aria-label={label}
      title={label}
      onClick={onToggle}
      className={cn(
        "focus-visible:ring-ring tv-touch flex shrink-0 items-center justify-center rounded-full outline-none focus-visible:ring-2",
        className,
      )}
    >
      <Star
        className={cn("size-4", channel.favorite && "text-warning-label")}
        fill={channel.favorite ? "currentColor" : "none"}
        aria-hidden="true"
      />
    </button>
  );
}
