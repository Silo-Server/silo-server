import { AlertTriangle } from "lucide-react";

import { useT, type MessageKey } from "@/i18n";

/** The line under a webhook URL that Sonarr or Radarr may not be able to open. */
export function WebhookAddressWarning({ message }: { message: MessageKey | null }) {
  const t = useT();
  if (!message) return null;
  return (
    <p className="text-warning flex items-start gap-1.5 text-xs">
      <AlertTriangle aria-hidden className="mt-px size-3.5 shrink-0" />
      <span className="min-w-0">{t(message)}</span>
    </p>
  );
}
