/**
 * Channels that cannot be played. The server says it of a channel in every
 * list, until its finding is a day old or the channel changes. What this tab
 * learned by trying one, a start just refused or a picture just played,
 * stands over that for as long: a day, or until it is tried again.
 */
import { useSyncExternalStore } from "react";

import type { TVChannel } from "@/api/v2/tv";
import { storage } from "@/utils/storage";

const FORGET_MS = 24 * 60 * 60 * 1000;
interface Finding {
  playable: boolean;
  timer: ReturnType<typeof setTimeout>;
}
const found = new Map<string, Finding>();
const listeners = new Set<() => void>();
const tell = () => {
  for (const listener of listeners) listener();
};

// A finding belongs to the profile that tried the channel.
const key = (channelId: string) => `${storage.get(storage.KEYS.PROFILE_ID) ?? ""}\n${channelId}`;

function note(channelId: string, playable: boolean) {
  const id = key(channelId);
  clearTimeout(found.get(id)?.timer);
  const timer = setTimeout(() => {
    found.delete(id);
    tell();
  }, FORGET_MS);
  found.set(id, { playable, timer });
  tell();
}

export const markPlayable = (channelId: string) => note(channelId, true);
export const markUnplayable = (channelId: string) => note(channelId, false);

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** Whether nobody can play this channel now, by this tab's own try or else by the server's word. */
export function useUnplayable(channel: Pick<TVChannel, "id" | "unplayable">) {
  const learned = useSyncExternalStore(
    subscribe,
    () => found.get(key(channel.id))?.playable,
    () => undefined,
  );
  // Any reason the server gives, also one this build does not know, means the same here.
  return learned === undefined ? Boolean(channel.unplayable) : !learned;
}
