import type { QueryClient } from "@tanstack/react-query";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { AdminSession } from "@/api/types";
import { estimateLivePlaybackPosition } from "@/hooks/admin/useLivePlaybackPosition";
import { adminKeys } from "@/hooks/queries/keys";
import { adminAuthorityScope } from "./adminAuthority";

export function adminSessionsKey(context: ProfileRequestContextSnapshot | null) {
  return [...adminKeys.sessions(), adminAuthorityScope(context)] as const;
}

// A session's pause state is decided by the record with the higher lifecycle
// number, as docs/realtime-api.md asks of monitors; a row without one counts
// as number 0.
function newerPauseState(row: AdminSession, seq: number | null | undefined) {
  return (seq ?? 0) > (row.lifecycle_seq ?? 0);
}

type LivePosition = Pick<AdminSession, "position_seconds" | "position_updated_at">;

function livePositionOf(value: unknown): LivePosition | undefined {
  if (typeof value !== "object" || value === null) return undefined;
  const { position_seconds: seconds, position_updated_at: at } = value as Record<string, unknown>;
  if (typeof seconds !== "number") return undefined;
  return {
    position_seconds: seconds,
    position_updated_at: typeof at === "string" ? at : undefined,
  };
}

/**
 * The row with a newer pause state. The row's position time predates a pause
 * or resume, and a resume extrapolated from it would count the pause as
 * playback, so a changed state takes a position that came with a fresh time.
 * Without one, a pause stops where the row's estimate has reached and a
 * resume holds the position still, until the next read brings a fresh time.
 */
function withPauseState(
  row: AdminSession,
  isPaused: boolean,
  seq: number,
  position: LivePosition | undefined,
): AdminSession {
  const next = { ...row, is_paused: isPaused, lifecycle_seq: seq };
  if (isPaused === row.is_paused) return next;
  if (position?.position_updated_at) return { ...next, ...position };
  const seconds = isPaused ? estimateLivePlaybackPosition(row, Date.now()) : row.position_seconds;
  return { ...next, position_seconds: seconds, position_updated_at: undefined };
}

/**
 * Applies a `session.paused` or `session.resumed` event to the cached session
 * list, so a row shows the new state without waiting for the coalesced
 * re-read.
 */
export function applyAdminSessionPauseEvent(
  queryClient: QueryClient,
  context: ProfileRequestContextSnapshot | null,
  data: unknown,
) {
  if (typeof data !== "object" || data === null) return;
  const { session_id: id, seq, state, session } = data as Record<string, unknown>;
  if (typeof id !== "string" || typeof seq !== "number") return;
  if (state !== "paused" && state !== "playing") return;
  const position = livePositionOf(session);
  queryClient.setQueryData<AdminSession[]>(adminSessionsKey(context), (rows) =>
    rows?.map((row) =>
      row.session_id === id && newerPauseState(row, seq)
        ? withPauseState(row, state === "paused", seq, position)
        : row,
    ),
  );
}

/**
 * Reads the session list for the cache, keeping a pause state the cache took
 * from an event while the read was in flight: that event is newer than the
 * read, which would otherwise put the old state back. The position and its
 * time stay with that state, as the event left them: the read's predate it,
 * even when a pause and a resume both arrived and the states look the same.
 */
export async function readAdminSessionsKeepingPauseEvents(
  queryClient: QueryClient,
  context: ProfileRequestContextSnapshot | null,
  read: () => Promise<AdminSession[]>,
): Promise<AdminSession[]> {
  const fetched = await read();
  // Look at the cache only now, after the read: the events that matter are
  // the ones applied while it ran.
  const cached = queryClient.getQueryData<AdminSession[]>(adminSessionsKey(context));
  if (!cached?.length) return fetched;
  const byID = new Map(cached.map((row) => [row.session_id, row]));
  return fetched.map((row) => {
    const previous = byID.get(row.session_id);
    return previous && newerPauseState(row, previous.lifecycle_seq)
      ? {
          ...row,
          is_paused: previous.is_paused,
          lifecycle_seq: previous.lifecycle_seq,
          position_seconds: previous.position_seconds,
          position_updated_at: previous.position_updated_at,
        }
      : row;
  });
}
