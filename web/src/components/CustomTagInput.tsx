import type { ProfileRequestContextSnapshot } from "@/api/client";
import { TagInput } from "@/components/TagInput";
import { normalizeCustomTag, useCatalogCustomTags } from "@/hooks/queries/customTags";
import { useT } from "@/i18n";

/**
 * A custom tags field. It keeps tags in the form the server stores them and
 * suggests the tags titles already carry; any other tag can be typed.
 */
export function CustomTagInput({
  id,
  "aria-label": ariaLabel,
  value,
  onChange,
  profileContext,
  suggest = true,
}: {
  id?: string;
  "aria-label"?: string;
  value: string[];
  onChange: (tags: string[]) => void;
  /** Lists the tags as this profile instead of the active one. */
  profileContext?: ProfileRequestContextSnapshot;
  /** False when no profile can list the tags: the field then suggests none and asks for none. */
  suggest?: boolean;
}) {
  const t = useT();
  const inUse = useCatalogCustomTags(profileContext, suggest);
  return (
    <TagInput
      id={id}
      aria-label={ariaLabel}
      value={value}
      onChange={onChange}
      placeholder={t("web.item.editMetadata.addCustomTag")}
      normalize={normalizeCustomTag}
      suggestions={inUse.data?.map((entry) => entry.tag) ?? []}
    />
  );
}
