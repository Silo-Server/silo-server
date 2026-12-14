import { useEffect, useState } from "react";
import { partyActivityText } from "@/lib/partyActivity";
import { useT } from "@/i18n";
import type { PartyActivity } from "@/lib/watchTogether";

export function PartyActivityCard({ event }: { event: PartyActivity }) {
  const t = useT();
  // The parent keys by event id. A scrub replaces the previous destination
  // in the same spot, without stacking notices or stealing focus.
  const [visible, setVisible] = useState(() => Date.now() < event.receivedAt + 2500);
  useEffect(() => {
    const timeout = window.setTimeout(
      () => setVisible(false),
      Math.max(0, event.receivedAt + 2500 - Date.now()),
    );
    return () => window.clearTimeout(timeout);
  }, [event.receivedAt]);
  return visible ? (
    <div
      role="status"
      aria-live="polite"
      className="pointer-events-none absolute start-4 top-20 z-40 max-w-[calc(100%-2rem)] rounded-2xl border border-white/15 bg-black/75 px-4 py-2.5 text-sm font-semibold text-white shadow-xl backdrop-blur-sm sm:max-w-md"
    >
      {partyActivityText(event, t)}
    </div>
  ) : null;
}
