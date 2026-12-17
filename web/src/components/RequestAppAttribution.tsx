import { Badge } from "@/components/ui/badge";
import { useT } from "@/i18n";

/** Keep the server's classification outside the app's chosen text direction. */
export function RequestAppAttribution({ name }: { name?: string }) {
  const t = useT();
  if (!name) return null;
  return (
    <span className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-1.5 text-xs">
      <Badge variant="outline">{t("web.settings.appKeys.row.kindApp")}</Badge>
      <bdi dir="auto" className="min-w-0 wrap-anywhere">
        {name}
      </bdi>
    </span>
  );
}
