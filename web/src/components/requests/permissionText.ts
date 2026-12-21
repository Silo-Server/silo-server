import { useServerText, useT } from "@/i18n";
import type { PermissionRow, RequestPermission } from "@/lib/requestPermissions";

/**
 * What to call a permission. One every request system shares is Silo's own
 * and reads in the interface language where the catalog has it; any other is
 * the plugin's text.
 */
export function usePermissionText() {
  const serverText = useServerText();
  return ({ key, shared, name, description }: RequestPermission) => ({
    name: shared ? serverText(`requests.permission.${key}.name`, undefined, name) : name,
    description: shared
      ? serverText(`requests.permission.${key}.description`, undefined, description)
      : description,
  });
}

export function useMediaTypeText() {
  const t = useT();
  return (mediaType: PermissionRow["mediaType"]) =>
    mediaType === "movie" ? t("web.requests.browse.movies") : t("web.requests.browse.series");
}
