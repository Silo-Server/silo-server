import { createContext, useContext } from "react";

/** What a channel's page is told of the Live page it was opened from. */
export interface WatchEntryState {
  /** That page's address: its search, group and view, for the way out of the channel. */
  browse?: string;
  /** How the player itself came to this channel: by channel up or down, or back after a refusal. */
  by?: "step" | "return";
  /** The profile the entry was made for: another one in this tab takes nothing from it. */
  profile?: string | null;
}

/** How a link to a channel opens it: spread on a `Link`, or passed to `navigate`. */
export interface WatchEntry {
  replace?: boolean;
  state?: WatchEntryState;
}

export const WatchEntryContext = createContext<WatchEntry>({});

export const useWatchEntry = () => useContext(WatchEntryContext);

/** The Live page's own part of an address, also of the one it has inside the player. */
export function browseOf(params: URLSearchParams): string {
  const browse = new URLSearchParams(params);
  browse.delete("dock");
  return browse.toString();
}
