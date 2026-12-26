import { lazy, Suspense, useState, useSyncExternalStore } from "react";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { wrappedSeason } from "./wrappedSeason";

const Invitation = lazy(() => import("./WrappedInvitation"));

function subscribe(onChange: () => void) {
  let timer: number;
  const schedule = () => {
    const now = new Date();
    const midnight = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1);
    clearTimeout(timer);
    timer = window.setTimeout(refresh, midnight.getTime() - now.getTime());
  };
  function refresh() {
    schedule();
    onChange();
  }
  schedule();
  document.addEventListener("visibilitychange", refresh);
  return () => {
    clearTimeout(timer);
    document.removeEventListener("visibilitychange", refresh);
  };
}

export interface ServerInvitationCopy {
  title: (year: string) => string;
  description: string;
  watch: string;
  storyTitle: string;
}
export function SeasonalWrapped({
  ready,
  admin,
}: {
  ready: boolean;
  admin?: ServerInvitationCopy;
}) {
  const season = useSyncExternalStore(subscribe, wrappedSeason);
  // A recap already on screen can finish after the invitation window closes.
  const [reading, setReading] = useState<number | null>(null);
  const year = reading ?? (ready ? season : null);
  if (!year) return null;
  return (
    <LocalErrorBoundary>
      <Suspense fallback={null}>
        <Invitation year={year} admin={admin} onReadingChange={setReading} />
      </Suspense>
    </LocalErrorBoundary>
  );
}
