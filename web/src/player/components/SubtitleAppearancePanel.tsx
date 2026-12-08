import { useCallback, useEffect } from "react";
import { toast } from "sonner";
import { captureProfileRequestContext, StaleApiRequestContextError } from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { useSubtitleBrightnessSetting } from "@/hooks/queries/subtitleBrightness";
import { ProfileDefaultOverrideClearError } from "@/hooks/queries/profileDefaults";
import { useAutosavedDraft } from "@/hooks/useAutosavedDraft";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import type { SubtitleBrightness, SubtitleDynamicRange } from "@/lib/subtitleBrightness";
import { useSubtitleAppearanceSetting } from "@/hooks/queries/subtitleAppearance";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import { SubtitleAppearancePanelView } from "@/components/settings/SubtitleAppearancePanelView";
import { SubtitleSettingsLoadError } from "@/components/settings/SubtitleSettingsLoadError";

interface SubtitleAppearancePanelProps {
  open: boolean;
  activeDynamicRange?: SubtitleDynamicRange;
  onClose: () => void;
}

/** Binds the in-player controls to the profile's subtitle appearance and brightness. */
export function SubtitleAppearancePanel(props: SubtitleAppearancePanelProps) {
  useOptionalAuth();
  return <ProfileAppearancePanel key={adminAuthorityScope()} {...props} />;
}

function ProfileAppearancePanel({
  open,
  activeDynamicRange,
  onClose,
}: SubtitleAppearancePanelProps) {
  const t = useT();
  const authority = captureProfileRequestContext();
  const brightnessSetting = useSubtitleBrightnessSetting();
  const brightnessDraft = useAutosavedDraft(
    brightnessSetting.brightness,
    JSON.stringify([adminAuthorityScope(authority), "profile-subtitle-brightness"]),
  );
  const { reset: syncBrightness } = brightnessDraft;
  useEffect(() => {
    syncBrightness(brightnessSetting.brightness);
  }, [brightnessSetting.brightness, syncBrightness]);

  function updateBrightness(patch: Partial<SubtitleBrightness>) {
    brightnessDraft.editPatch(patch, async (edits) => {
      try {
        return await brightnessSetting.save(edits, authority);
      } catch (error) {
        if (error instanceof StaleApiRequestContextError) throw error;
        toast.error(
          error instanceof ProfileDefaultOverrideClearError
            ? t("web.settings.device.settingResetFailed")
            : t("web.settings.subtitleAppearance.saveFailed"),
        );
        throw error;
      }
    });
  }

  const {
    appearance,
    save,
    reset,
    isReady: appearanceReady,
    loadFailure: appearanceLoadFailure,
  } = useSubtitleAppearanceSetting();
  const canReset = appearanceReady && brightnessSetting.canReset;
  const loadFailure = appearanceLoadFailure ?? brightnessSetting.loadFailure;

  const update = useCallback(
    (patch: Partial<SubtitleAppearance>) => {
      // Best effort: a failed tweak in the player leaves the previous value in
      // place and the next change retries, which beats interrupting playback
      // with an error dialog.
      void save({ ...appearance, ...patch }).catch(() => undefined);
    },
    [appearance, save],
  );

  function resetDefaults() {
    if (!canReset) return;
    void reset().catch(() => undefined);
    if (!brightnessSetting.isSupported) return;
    let inherited = brightnessSetting.brightness;
    brightnessDraft.clear(
      async () => {
        try {
          inherited = await brightnessSetting.reset(authority);
        } catch (error) {
          if (!(error instanceof StaleApiRequestContextError)) {
            toast.error(t("web.settings.subtitleAppearance.resetFailed"));
          }
          throw error;
        }
      },
      () => inherited,
    );
  }

  return (
    <SubtitleAppearancePanelView
      open={open}
      value={appearance}
      onChange={update}
      brightnessSupported={brightnessSetting.isSupported}
      brightness={brightnessDraft.value}
      brightnessDisabled={!brightnessSetting.isReady}
      activeDynamicRange={activeDynamicRange}
      onBrightnessChange={updateBrightness}
      onClose={onClose}
      resetDisabled={!canReset}
      loadFeedback={loadFailure && <SubtitleSettingsLoadError failure={loadFailure} />}
      onReset={resetDefaults}
    />
  );
}
