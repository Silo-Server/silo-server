import type { ProfileRequestContextSnapshot } from "@/api/client";
import { CustomTagInput } from "@/components/CustomTagInput";
import { useT } from "@/i18n";
import type { ProfileDraft } from "@/lib/profile-management";
import { ProfileSwitchCard } from "./ProfileSwitchCard";

type TagDraft = Pick<ProfileDraft, "excludedTagsEnabled" | "excludedTags">;

/**
 * The profile editor's tag limit: a switch, and when it is on, the custom
 * tags whose titles the profile can't see. Turning the switch off keeps the
 * tags in the draft, as the library card keeps its libraries.
 */
export function ProfileExcludedTags({
  draft: { excludedTagsEnabled: enabled, excludedTags: tags },
  error,
  profileContext,
  suggest,
  onChange,
}: {
  draft: TagDraft;
  error?: string;
  /** Lists the tags as this profile instead of the active one, as the editor saves. */
  profileContext?: ProfileRequestContextSnapshot;
  /** Whether a profile can list the tags titles carry to suggest them. */
  suggest: boolean;
  onChange: (change: Partial<TagDraft>) => void;
}) {
  const t = useT();
  return (
    <ProfileSwitchCard
      label={t("web.profiles.excludedTags.title")}
      hint={t("web.profiles.excludedTags.hint")}
      checked={enabled}
      onCheckedChange={(checked) => onChange({ excludedTagsEnabled: checked })}
    >
      {enabled ? (
        <div className="space-y-2">
          <CustomTagInput
            aria-label={t("web.profiles.excludedTags.title")}
            value={tags}
            onChange={(next) => onChange({ excludedTags: next })}
            profileContext={profileContext}
            suggest={suggest}
          />
          {error ? <p className="text-destructive text-sm">{error}</p> : null}
        </div>
      ) : null}
    </ProfileSwitchCard>
  );
}
