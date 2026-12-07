import { useCallback, useEffect } from "react";
import { toast } from "sonner";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { useSubtitleBrightnessSetting } from "@/hooks/queries/subtitleBrightness";
import { ProfileDefaultOverrideClearError } from "@/hooks/queries/profileDefaults";
import { useAutosavedDraft } from "@/hooks/useAutosavedDraft";
import { useT } from "@/i18n";
import {
  DEFAULT_SUBTITLE_BRIGHTNESS,
  type SubtitleBrightness,
  type SubtitleDynamicRange,
} from "@/lib/subtitleBrightness";
import { useSubtitleAppearanceSetting } from "@/hooks/queries/subtitleAppearance";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import { SubtitleAppearancePanelView } from "@/components/settings/SubtitleAppearancePanelView";

interface SubtitleAppearancePanelProps {
  open: boolean;
  activeDynamicRange?: SubtitleDynamicRange;
  onClose: () => void;
}

/** Binds the in-player controls to the profile's subtitle appearance and brightness. */
export function SubtitleAppearancePanel({
  open,
  activeDynamicRange,
  onClose,
}: SubtitleAppearancePanelProps) {
  const t = useT();
  const brightnessSetting = useSubtitleBrightnessSetting();
  const brightnessDraft = useAutosavedDraft(
    brightnessSetting.brightness,
    JSON.stringify([adminAuthorityScope(), "profile-subtitle-brightness"]),
  );
  const { reset: syncBrightness } = brightnessDraft;
  useEffect(() => {
    syncBrightness(brightnessSetting.brightness);
  }, [brightnessSetting.brightness, syncBrightness]);

  function updateBrightness(patch: Partial<SubtitleBrightness>) {
    const authority = captureProfileRequestContext();
    brightnessDraft.editPatch(patch, async (edits) => {
      if (authority && !isCapturedProfileAuthorityActive(authority)) {
        throw new Error("Profile changed before subtitle brightness could be saved");
      }
      try {
        return await brightnessSetting.save(edits);
      } catch (error) {
        toast.error(
          error instanceof ProfileDefaultOverrideClearError
            ? t("web.settings.device.settingResetFailed")
            : t("web.settings.subtitleAppearance.saveFailed"),
        );
        throw error;
      }
    });
  }

  const { appearance, save, reset } = useSubtitleAppearanceSetting();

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
    void reset().catch(() => undefined);
    if (!brightnessSetting.isReady) return;
    const authority = captureProfileRequestContext();
    brightnessDraft.clear(
      async () => {
        if (authority && !isCapturedProfileAuthorityActive(authority)) {
          throw new Error("Profile changed before subtitle brightness could be reset");
        }
        try {
          await brightnessSetting.reset();
        } catch (error) {
          toast.error(t("web.settings.subtitleAppearance.resetFailed"));
          throw error;
        }
      },
      () => DEFAULT_SUBTITLE_BRIGHTNESS,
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
      onReset={resetDefaults}
    />
  );
}
