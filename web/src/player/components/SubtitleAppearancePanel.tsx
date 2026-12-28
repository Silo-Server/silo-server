import { useCallback, useEffect, useMemo } from "react";
import { toast } from "sonner";
import { captureProfileRequestContext, StaleApiRequestContextError } from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { useSubtitleBrightnessSetting } from "@/hooks/queries/subtitleBrightness";
import { useAutosavedDraft } from "@/hooks/useAutosavedDraft";
import { useOptionalAuth } from "@/hooks/useAuth";
import { useT } from "@/i18n";
import type { SubtitleBrightness, SubtitleDynamicRange } from "@/lib/subtitleBrightness";
import { useSubtitleAppearanceSetting } from "@/hooks/queries/subtitleAppearance";
import { useSubtitlePlaceDraft } from "@/hooks/useSubtitlePlaceDraft";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import { UNMOVED } from "@/lib/subtitlePosition";
import { moveBlockedText, type SubtitleMoveRow } from "../hooks/useSubtitleMove";
import { SubtitleAppearancePanelView } from "@/components/settings/SubtitleAppearancePanelView";
import { SubtitleSettingsLoadError } from "@/components/settings/SubtitleSettingsLoadError";

interface SubtitleAppearancePanelProps {
  open: boolean;
  activeDynamicRange?: SubtitleDynamicRange;
  /** The subtitles on screen, if any. */
  onScreen?: SubtitleMoveRow;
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
  onScreen,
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
        toast.error(t("web.settings.subtitleAppearance.saveFailed"));
        throw error;
      }
    });
  }

  const {
    appearance,
    place: savedPlace,
    canMove,
    save,
    reset,
    isReady: appearanceReady,
    loadFailure: appearanceLoadFailure,
  } = useSubtitleAppearanceSetting();
  const canReset = appearanceReady && brightnessSetting.canReset;
  const loadFailure = appearanceLoadFailure ?? brightnessSetting.loadFailure;

  // Steps come faster than saves, so the position goes through its own draft.
  const saved = useMemo(
    () => ({ position: appearance.position, place: savedPlace }),
    [appearance.position, savedPlace],
  );
  const { position, place, move, pickPreset, discardPreset, flush } = useSubtitlePlaceDraft(
    saved,
    save,
  );
  const value = useMemo(() => ({ ...appearance, position }), [appearance, position]);
  const fixed = onScreen?.fixedTrack === true;

  const update = useCallback(
    (patch: Partial<SubtitleAppearance>) => {
      if (patch.position) {
        pickPreset(patch.position, { keepPlace: fixed });
        return;
      }
      // Best effort: a failed tweak in the player leaves the previous value in
      // place and the next change retries, which beats interrupting playback
      // with an error dialog.
      void save(patch).catch(() => undefined);
    },
    [fixed, pickPreset, save],
  );

  function resetDefaults() {
    if (!canReset) return;
    discardPreset();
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
      value={value}
      place={fixed ? UNMOVED : place}
      onPlaceChange={canMove ? move : undefined}
      moveBlockedReason={onScreen?.blocked ? moveBlockedText(t, onScreen.blocked) : undefined}
      onChange={update}
      brightnessSupported={brightnessSetting.isSupported}
      brightness={brightnessDraft.value}
      brightnessDisabled={!brightnessSetting.isReady}
      activeDynamicRange={activeDynamicRange}
      drawn={onScreen?.drawn}
      onBrightnessChange={updateBrightness}
      onClose={() => {
        flush();
        onClose();
      }}
      resetDisabled={!canReset}
      loadFeedback={loadFailure && <SubtitleSettingsLoadError failure={loadFailure} />}
      onReset={resetDefaults}
    />
  );
}
