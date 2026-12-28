import { useEffect, useState, useSyncExternalStore } from "react";
import { serverClockOffsetMs, subscribeServerClock } from "@/lib/tv/serverClock";

/**
 * The server's current time: this device's clock plus the offset the last TV
 * response measured. Ticks every `intervalMs`, and at once when the tab
 * becomes visible again, since timers are throttled or stopped while it is
 * hidden.
 */
export function useServerNow(intervalMs = 20_000, options?: { enabled?: boolean }): number {
  const offsetMs = useSyncExternalStore(subscribeServerClock, serverClockOffsetMs, () => 0);
  const [deviceNow, setDeviceNow] = useState(() => Date.now());
  // Off, nothing ticks: a component with nothing on screen keeps no timer.
  const enabled = options?.enabled ?? true;
  useEffect(() => {
    if (!enabled) return;
    const tick = () => setDeviceNow(Date.now());
    const timer = setInterval(tick, intervalMs);
    const onVisible = () => {
      if (document.visibilityState === "visible") tick();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [intervalMs, enabled]);
  return deviceNow + offsetMs;
}
