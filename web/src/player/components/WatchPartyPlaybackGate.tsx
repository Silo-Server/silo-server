import { useEffect, useState, type ReactNode } from "react";
import "@/styles/player-hud.css";
import { readWatchTogetherCapabilities } from "@/api/v2/watchTogetherCapabilities";
import { useT } from "@/i18n";
import { usePlayerConfig } from "../context/PlayerConfigContext";
import { playbackCapabilitiesV2 } from "../start-v2";
import type { WatchPageProps } from "../types";

// A server that serves rooms but advertises no room socket is current but has
// no Redis, which the room socket's one-time handshake credentials need. An
// older server, or a failed read, keeps the generic "needs an update" text.
async function watchPartyNeedsRedis(): Promise<boolean> {
  try {
    const caps = await readWatchTogetherCapabilities();
    return caps.state === "available" && caps.socket_protocol === "";
  } catch {
    return false;
  }
}

/**
 * Shows the player of a Watch Party only on a server that can run one, and
 * says why not otherwise.
 */
export function WatchPartyPlaybackGate({
  onExit,
  roomToken,
  children,
}: {
  roomToken: WatchPageProps["watchTogetherRoomToken"];
  onExit: WatchPageProps["onExit"];
  /** The player, mounted once the server is known to support the party. */
  children: ReactNode;
}) {
  const t = useT();
  const config = usePlayerConfig();
  const [status, setStatus] = useState<
    "checking" | "supported" | "unsupported" | "redisRequired" | "failed"
  >("checking");
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    let cancelled = false;
    void playbackCapabilitiesV2(config)
      .then(async ({ features }) => {
        if (
          features.includes("watch_party_coordinator_v1") &&
          features.includes("fixed_media_file_v1")
        ) {
          return "supported" as const;
        }
        return (await watchPartyNeedsRedis())
          ? ("redisRequired" as const)
          : ("unsupported" as const);
      })
      .then((next) => {
        if (!cancelled) setStatus(next);
      })
      .catch(() => {
        if (!cancelled) setStatus("failed");
      });
    return () => {
      cancelled = true;
    };
  }, [config, attempt]);

  if (status === "supported" && roomToken) return children;
  return (
    <div className="hud fixed inset-0 z-50 flex items-center justify-center bg-black px-6">
      <div className="hud-card flex w-full max-w-md flex-col items-center gap-4 px-8 py-8 text-center">
        <p className="text-lg font-semibold">
          {status === "checking"
            ? t("web.player.watchTogether.checkingSupport")
            : t("web.player.watchTogether.unavailable")}
        </p>
        {status !== "checking" && (
          <p className="text-sm leading-relaxed text-[var(--hud-ash)]">
            {status === "unsupported"
              ? t("web.player.watchTogether.unsupported")
              : status === "redisRequired"
                ? t("web.player.watchTogether.redisRequired")
                : t("web.player.watchTogether.checkFailed")}
          </p>
        )}
        {status === "failed" && (
          <button
            type="button"
            className="hud-primary-btn"
            onClick={() => {
              setStatus("checking");
              setAttempt((value) => value + 1);
            }}
          >
            {t("web.player.watch.tryAgain")}
          </button>
        )}
        <button
          type="button"
          className="hud-secondary-btn"
          onClick={() => {
            void onExit();
          }}
        >
          {t("player.goBack")}
        </button>
      </div>
    </div>
  );
}
