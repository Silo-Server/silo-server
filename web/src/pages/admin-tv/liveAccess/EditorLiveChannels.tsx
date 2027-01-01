import type { LiveAccessProfileSummary } from "@/api/v2/adminTvLiveAccess";
import { useT } from "@/i18n";

import { EditProfileChannels, useProfileChannelsText } from "./ProfileLiveLine";

/** A profile's live channels in the profile editor, for an administrator. */
export function EditorLiveChannels({
  summary,
  name,
  user,
  kids,
  rating,
  changed,
}: {
  summary: LiveAccessProfileSummary;
  name: string;
  user: { id: string; name: string };
  /** The kids switch and the rating limit as the editor has them now. */
  kids: boolean;
  rating: string;
  /** The switch or a limit is not as it was saved. */
  changed: boolean;
}) {
  const t = useT();
  const text = useProfileChannelsText();
  return (
    <div className="border-border/60 space-y-1 rounded-lg border p-3 text-sm">
      <p className="flex flex-wrap gap-x-1.5 font-medium">
        <span>{t("web.admin.tv.liveAccess.profiles.editorTitle")}</span>
        <span className="text-muted-foreground font-normal">{text(summary, user.name)}</span>
      </p>
      <p className="text-muted-foreground text-xs">
        {rating
          ? t("web.admin.tv.liveAccess.profiles.editorUpTo", { rating })
          : kids
            ? t("web.admin.tv.liveAccess.profiles.editorKidsDefault")
            : t("web.admin.tv.liveAccess.profiles.editorRegular", { user: user.name })}
      </p>
      {changed ? (
        <p role="status" className="text-xs">
          {t("web.admin.tv.liveAccess.profiles.editorAfterSave")}
        </p>
      ) : summary.limited ? (
        <EditProfileChannels
          profileId={summary.profile_id}
          name={name}
          user={user}
          variant="link"
        />
      ) : null}
    </div>
  );
}
