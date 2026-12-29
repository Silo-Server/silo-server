import { Trash2 } from "lucide-react";

import type { AdminTvSource } from "@/api/v2/adminTvLive";
import { PageHeader } from "@/components/page/PageHeader";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Switch } from "@/components/ui/switch";
import { useT } from "@/i18n";

import { KIND_TEXT } from "./liveText";

/** The top of a live source's page: what it is, its switch, and deleting it. */
export function SourceHeader({
  source,
  health,
  locked,
  onSwitch,
  onDelete,
}: {
  /** The source as the form holds it, and as the server last said it does. */
  source: AdminTvSource;
  health: Pick<AdminTvSource, "channel_count" | "status">;
  locked: boolean;
  /** Asks about turning it on or off. */
  onSwitch: (enabled: boolean) => void;
  onDelete: () => void;
}) {
  const t = useT();
  return (
    <PageHeader
      title={<span dir="auto">{source.name}</span>}
      eyebrow={<Badge variant="secondary">{t(KIND_TEXT[source.kind])}</Badge>}
      subtitle={
        source.enabled
          ? t("web.admin.tv.live.detail.onHelp")
          : health.channel_count === 0
            ? t(
                health.status === "failed"
                  ? "web.admin.tv.live.detail.newFailedHelp"
                  : "web.admin.tv.live.detail.newHelp",
              )
            : t("web.admin.tv.live.detail.offHelp")
      }
      actions={
        <>
          <label className="flex items-center gap-2 text-sm font-medium">
            <Switch
              aria-label={t("web.admin.tv.live.detail.enabled")}
              checked={source.enabled}
              disabled={locked}
              onCheckedChange={onSwitch}
            />
            {t(
              source.enabled ? "web.admin.tv.channels.state.on" : "web.admin.tv.channels.state.off",
            )}
          </label>
          <Button type="button" variant="outline" onClick={onDelete}>
            <Trash2 className="size-4" aria-hidden="true" />
            {t("web.admin.tv.live.detail.delete")}
          </Button>
        </>
      }
    />
  );
}
