import { useCallback, useLayoutEffect, useRef } from "react";
import { getProfileToken } from "@/api/client";
import type { Profile } from "@/api/types";
import { useAuth } from "@/hooks/useAuth";
import { storage } from "@/utils/storage";

export type SyncProfileField = (field: string) => (updated: Profile) => void;

/**
 * Applies a tour step's saved profile field to the active profile. A step can
 * unmount while its save is in flight, so this lives with the tour, not the
 * step. Each field takes the response of its newest pick that saved, and only
 * that field is copied, so one step's response can't undo another's. A
 * response for a profile that is no longer selected is dropped.
 */
export function useProfileFieldSync(): SyncProfileField {
  const { selectProfile } = useAuth();
  const latest = useRef(selectProfile);
  useLayoutEffect(() => {
    latest.current = selectProfile;
  }, [selectProfile]);
  const picks = useRef(new Map<string, { picked: number; applied: number }>());
  return useCallback((field) => {
    const entry = picks.current.get(field) ?? { picked: 0, applied: 0 };
    picks.current.set(field, entry);
    const pick = ++entry.picked;
    return (updated) => {
      // The tour may have closed and the profile been edited or another one
      // picked since, so build on the live stored profile, not the last one
      // the tour saw.
      const live = readStoredProfile();
      const liveId = storage.get(storage.KEYS.PROFILE_ID);
      if (pick < entry.applied || liveId !== updated.id || live?.id !== updated.id) return;
      entry.applied = pick;
      const value = (updated as unknown as Record<string, unknown>)[field];
      latest.current({ ...live, [field]: value }, getProfileToken() ?? undefined);
    };
  }, []);
}

function readStoredProfile(): Profile | null {
  const raw = storage.get(storage.KEYS.CURRENT_PROFILE);
  if (!raw) return null;
  try {
    return JSON.parse(raw) as Profile;
  } catch {
    return null;
  }
}
