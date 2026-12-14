import type { RequestIntegration } from "@/api/types";
import { providerMonogram } from "@/lib/monogram";
import { cn } from "@/lib/utils";

import { serverKind, serverTypeLabel, type RequestRouterInstallation } from "./requestServerModel";

const KIND_CLASSES: Record<string, string> = {
  radarr: "bg-amber-500/20 text-amber-700 dark:text-amber-300",
  sonarr: "bg-sky-500/20 text-sky-700 dark:text-sky-300",
};

export function RequestServerBadge({
  server,
  installations,
  className,
}: {
  server: RequestIntegration;
  installations: RequestRouterInstallation[];
  className?: string;
}) {
  return (
    <span
      aria-hidden="true"
      className={cn(
        "grid size-9 shrink-0 place-items-center rounded-lg text-sm font-bold tracking-tight",
        KIND_CLASSES[serverKind(server)] ?? "bg-violet-500/20 text-violet-700 dark:text-violet-300",
        className,
      )}
    >
      {providerMonogram(serverTypeLabel(server, installations))}
    </span>
  );
}
