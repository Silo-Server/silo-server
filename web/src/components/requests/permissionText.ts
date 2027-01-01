import { useServerText, useT } from "@/i18n";
import { useRequestSystemStatus } from "@/hooks/queries/useRequestSystem";
import type { RequestPermission } from "@/lib/requestPermissions";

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

/**
 * What to call a media type, as a heading: Silo's word for movies and series,
 * and the request system's for any other.
 */
export function useMediaTypeText() {
  const t = useT();
  const names = useRequestSystemStatus().data?.media_type_names;
  return (mediaType: string) => {
    if (mediaType === "movie") return t("web.requests.browse.movies");
    if (mediaType === "series") return t("web.requests.browse.series");
    return names?.[mediaType] ?? mediaType;
  };
}
