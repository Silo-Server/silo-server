import { cn } from "@/lib/utils";

// Five figures wide ("12345", "123.1"), set to the right so the names after
// it start on one line down a list. A longer number takes the room it needs.
const BOX = "min-w-[5ch] shrink-0 text-end text-sm leading-tight font-bold tabular-nums";

/**
 * A channel's number, the same wherever a channel is listed: before the
 * name, in figures of one width, heavier than the name's own line of facts.
 * A channel without a number draws nothing. In a list whose channels are
 * numbered (`data-numbered` on a `group/lineup` around it), `aligned` keeps
 * the number's place empty instead, so every name starts at the same place;
 * in a list where no channel has a number there is no such place at all.
 */
export function ChannelNumber({
  number,
  aligned = false,
  className,
}: {
  number: string | null | undefined;
  aligned?: boolean;
  className?: string;
}) {
  if (number)
    return (
      // Left to right in every language: "12-1" and "12A" read as they are written.
      <span
        dir="ltr"
        data-testid="channel-number"
        className={cn(BOX, "text-foreground", className)}
      >
        {number}
      </span>
    );
  return aligned ? (
    <span
      aria-hidden="true"
      data-channel-number-place=""
      // From tablet width up: a phone's rows have no column to keep.
      className={cn(BOX, "hidden sm:group-data-[numbered]/lineup:inline-block", className)}
    />
  ) : null;
}
