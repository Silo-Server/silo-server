import type { RequestIntegration } from "@/api/types";
import { PluginMonogram } from "@/components/admin/plugins/PluginVisuals";
import { cn } from "@/lib/utils";

import { serverKind } from "@/lib/adminRequestRouterLegacy";
import { serverTypeLabel, type RequestRouterInstallation } from "./requestServerModel";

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
    <PluginMonogram
      name={serverTypeLabel(server, installations)}
      className={cn(
        KIND_CLASSES[serverKind(server)] ?? "bg-violet-500/20 text-violet-700 dark:text-violet-300",
        className,
      )}
    />
  );
}
