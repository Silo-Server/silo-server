import { startTransition, useDeferredValue, useEffect, useMemo, useRef, useState } from "react";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import {
  adminLogsSocketProtocols,
  buildAdminLogsSocketQuery,
  buildAdminLogsSocketUrl,
  mintAdminLogsSocketTicket,
} from "@/api/v2/adminLogsSocket";
import type {
  AdminLogAppendMessage,
  AdminLogErrorMessage,
  AdminLogSnapshotMessage,
  AdminLogStream,
  AdminLogStreamMessage,
  AuditLogEntry,
  OperationalLogEntry,
} from "@/api/types";
import type { AdminLogQuery } from "@/hooks/queries/admin/logs";
import { t } from "@/i18n";

type StreamEntryMap = {
  app: OperationalLogEntry;
  audit: AuditLogEntry;
};

type ConnectionState = "connecting" | "live" | "disconnected";

const APPEND_FLUSH_MS = 75;

export interface AdminLogStreamResult<TEntry> {
  rows: TEntry[];
  /** True once a snapshot for the current selection has arrived, even an empty one. */
  hasSnapshot: boolean;
  nextCursor?: string;
  isConnecting: boolean;
  isLive: boolean;
  error?: string;
  connectionState: ConnectionState;
  /** Force a fresh connection attempt (the stream does not auto-retry on drop). */
  reconnect: () => void;
}

function applyAdminLogAppend<T extends { id: number }>(rows: T[], entry: T, limit: number) {
  const next = [entry, ...rows.filter((row) => row.id !== entry.id)];
  return next.slice(0, limit);
}

function applyAdminLogAppends<T extends { id: number }>(rows: T[], entries: T[], limit: number) {
  return entries.reduce((current, entry) => applyAdminLogAppend(current, entry, limit), rows);
}

export function useAdminLogStream<TStream extends AdminLogStream>(
  stream: TStream,
  params: AdminLogQuery,
  enabled: boolean,
): AdminLogStreamResult<StreamEntryMap[TStream]> {
  const [rows, setRows] = useState<StreamEntryMap[TStream][]>([]);
  const [rowScope, setRowScope] = useState("");
  const [nextCursor, setNextCursor] = useState<string>();
  const [connectionState, setConnectionState] = useState<ConnectionState>("disconnected");
  const [error, setError] = useState<string>();
  const [reconnectNonce, setReconnectNonce] = useState(0);
  const attemptedNonce = useRef(reconnectNonce);

  const deferredParams = useDeferredValue(params);
  const queryString = useMemo(() => buildAdminLogsSocketQuery(deferredParams), [deferredParams]);
  const limit = deferredParams.limit ?? 100;
  const connectionSelection = `${stream}:${queryString}`;
  const selection = `${stream}:${buildAdminLogsSocketQuery(params)}`;
  const rowsMatchSelection = rowScope === selection;
  // Until a snapshot for the current selection arrives there is nothing to
  // show yet, which is not the same as no matches.
  const awaitingSnapshot = enabled && !rowsMatchSelection && connectionState !== "disconnected";

  useEffect(() => {
    if (!enabled) {
      setConnectionState("disconnected");
      setError(undefined);
      return;
    }

    let ws: WebSocket | null = null;
    let appendQueue: StreamEntryMap[TStream][] = [];
    let flushTimer: number | null = null;

    const clearFlushTimer = () => {
      if (flushTimer !== null) {
        window.clearTimeout(flushTimer);
        flushTimer = null;
      }
    };

    const flushAppends = () => {
      flushTimer = null;
      if (appendQueue.length === 0) {
        return;
      }

      const pending = appendQueue;
      appendQueue = [];
      startTransition(() => {
        setRows((current) => applyAdminLogAppends(current, pending, limit));
      });
    };

    const scheduleFlush = () => {
      if (flushTimer !== null) {
        return;
      }
      flushTimer = window.setTimeout(flushAppends, APPEND_FLUSH_MS);
    };

    // Any previous socket is closed by now. Report the pending attempt as
    // connecting so a changed selection reads as loading, not as live with no
    // matches, while the attempt below waits out its debounce.
    setConnectionState("connecting");
    setError(undefined);

    // Debounce every attempt except the one an explicit reconnect() starts, so
    // filter changes after a reconnect still wait for typing to settle.
    // Authority is captured once per connection attempt: the credential is
    // minted under it, and frames arriving after it changed are discarded.
    let closedByEffect = false;
    const reconnectRequested = reconnectNonce !== attemptedNonce.current;
    attemptedNonce.current = reconnectNonce;
    const connectDelay = reconnectRequested ? 0 : 250;
    const connectTimer = window.setTimeout(() => {
      const authority = captureProfileRequestContext();
      if (!authority) {
        setConnectionState("disconnected");
        setError(t("web.admin.logs.stream.selectProfile"));
        return;
      }
      const authorityActive = () => isCapturedProfileAuthorityActive(authority);
      void mintAdminLogsSocketTicket(authority)
        .then((ticket) => {
          if (closedByEffect || !authorityActive()) return;
          const url = buildAdminLogsSocketUrl(stream, deferredParams, window.location);
          try {
            ws = new WebSocket(url, adminLogsSocketProtocols(ticket.ticket));
          } catch {
            setConnectionState("disconnected");
            setError(t("web.admin.logs.stream.openFailed"));
            return;
          }
          const socket = ws;
          socket.onopen = () => {
            if (closedByEffect || !authorityActive()) {
              socket.close();
              return;
            }
            setConnectionState("live");
          };
          socket.onmessage = (event) => {
            if (closedByEffect || !authorityActive()) return;
            const message = parseAdminLogStreamMessage(event.data);
            if (!message) {
              return;
            }
            if (message.type === "snapshot") {
              appendQueue = [];
              clearFlushTimer();
              startTransition(() => {
                setRows(message.entries as StreamEntryMap[TStream][]);
                setRowScope(connectionSelection);
                setNextCursor(message.next_cursor);
                setError(undefined);
              });
              return;
            }
            if (message.type === "append") {
              appendQueue.push(message.entry as StreamEntryMap[TStream]);
              scheduleFlush();
              return;
            }
            setError(message.message);
          };
          socket.onerror = () => {
            if (closedByEffect) return;
            setConnectionState("disconnected");
            setError(t("web.admin.logs.stream.disconnected"));
          };
          socket.onclose = () => {
            if (closedByEffect) return;
            setConnectionState("disconnected");
          };
        })
        .catch(() => {
          if (closedByEffect || !authorityActive()) return;
          setConnectionState("disconnected");
          setError(t("web.admin.logs.stream.openFailed"));
        });
    }, connectDelay);

    return () => {
      closedByEffect = true;
      window.clearTimeout(connectTimer);
      clearFlushTimer();
      if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
        ws.close();
      }
    };
  }, [stream, queryString, limit, enabled, deferredParams, reconnectNonce, connectionSelection]);

  return {
    // A failed handshake for new filters must not display the old matches.
    rows: rowsMatchSelection ? rows : [],
    hasSnapshot: rowsMatchSelection,
    nextCursor: rowsMatchSelection ? nextCursor : undefined,
    isConnecting: connectionState === "connecting" || awaitingSnapshot,
    isLive: connectionState === "live",
    error,
    connectionState,
    reconnect: () => setReconnectNonce((n) => n + 1),
  };
}

function parseAdminLogStreamMessage(value: unknown): AdminLogStreamMessage | null {
  if (typeof value !== "string") {
    return null;
  }

  try {
    const parsed = JSON.parse(value) as
      | AdminLogSnapshotMessage
      | AdminLogAppendMessage
      | AdminLogErrorMessage;
    if (!parsed || typeof parsed.type !== "string") {
      return null;
    }
    return parsed;
  } catch {
    return null;
  }
}
