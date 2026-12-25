import { createContext, useContext } from "react";

/**
 * Only the guide inside the player has a tuned station. Its ID takes
 * precedence over the delayed last-channel setting and makes a tune replace
 * the existing watch entry so Back cannot restart an earlier station.
 */
export const DockedChannelContext = createContext<string | undefined>(undefined);

export function useDockedChannelId() {
  return useContext(DockedChannelContext);
}
