import { useState } from "react";
import { setChange } from "./channelSave";

export function useChannelMemberships(initial: readonly string[]) {
  // The TV collections that list the channel. The channel's validator does
  // not cover them: they are saved by themselves.
  const [memberships, setMemberships] = useState<string[]>(() => [...initial]);
  // The set those ticks were made from. It follows the server while nothing
  // is ticked or unticked here, and stays while something is: what this admin
  // changed is always the difference from it, never from a newer read.
  const [membershipBase, setMembershipBase] = useState<string[]>(() => [...initial]);
  const changes = setChange(membershipBase, memberships);
  const membershipsDirty = changes.add.length > 0 || changes.remove.length > 0;
  /** Takes the server's set where this admin has nothing unsaved in it. */
  const followMemberships = (now: readonly string[], saved: boolean) => {
    if (saved || !membershipsDirty) {
      setMemberships([...now]);
      setMembershipBase([...now]);
    }
  };
  return {
    memberships,
    setMemberships,
    membershipsDirty,
    followMemberships,
    changes: membershipsDirty ? changes : undefined,
  };
}
