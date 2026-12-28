import { useT } from "@/i18n";
import { useSubtitlePlaceSupported, type SubtitleChange } from "@/hooks/queries/subtitleAppearance";
import { useSubtitleAppearanceDraft } from "@/hooks/useSubtitleAppearanceDraft";
import { UNMOVED } from "@/lib/subtitlePosition";
import { SubtitleAppearancePanelView } from "@/components/settings/SubtitleAppearancePanelView";
import type { AdminDeviceSetting } from "@/hooks/queries/admin/users";

interface AdminSubtitleAppearanceDialogProps {
  /**
   * The setting being edited. The parent mounts the dialog only while it is
   * open, so each open starts its draft from this value, unless a save from
   * an earlier open is still in flight; then it continues from that save. The setting may be a
   * real override or a synthesized default-row from the manifest;
   * `isOverride` decides whether the reset action is offered.
   */
  setting: AdminDeviceSetting;
  /**
   * Whether the underlying setting is a real device override (vs. a
   * synthesized default that hasn't been written yet). Drives the footer
   * "Reset override" affordance.
   */
  isOverride: boolean;
  /** The stored place on the device, null when the text was not moved there. */
  place: unknown;
  /** Close affordance — clear the parent's `setting` state. */
  onClose: () => void;
  /**
   * Persist the style, the place or both, settling once the server answers.
   * The parent fires the actual mutation (so the dialog stays decoupled from
   * the network layer) and reports failures.
   */
  onSave: (setting: AdminDeviceSetting, change: SubtitleChange) => Promise<unknown>;
  /**
   * Removes the override on the device. Only invoked when `isOverride`. A
   * returned promise settles when the clear does.
   */
  onReset: (setting: AdminDeviceSetting) => void | Promise<unknown>;
  /**
   * The stored value the device resolves to without its override (the
   * profile's own, else the app default). Edits made after a reset build on
   * it; without it they build on the app default.
   */
  inherited?: string;
}

/**
 * Admin override editor for the `subtitle_appearance` device setting.
 * Reuses the same {@link SubtitleAppearancePanelView} the player presents
 * to end users — same preview, same controls — so admin overrides land in
 * exactly the same shape clients consume.
 *
 * Each change shows at once and saves in the background; a change the server
 * rejects drops back out of the preview, so the footer's "saved" status holds.
 */
export function AdminSubtitleAppearanceDialog({
  setting,
  isOverride,
  place,
  onClose,
  onSave,
  onReset,
  inherited,
}: AdminSubtitleAppearanceDialogProps) {
  const t = useT();
  const draft = useSubtitleAppearanceDraft({ style: setting.value, place }, [
    setting.user_id,
    setting.profile_id,
    setting.device_id,
    setting.key,
  ]);
  const canMove = useSubtitlePlaceSupported();

  const handleChange = (patch: SubtitleChange) =>
    draft.edit(canMove && patch.position ? { ...patch, place: UNMOVED } : patch, (change) =>
      onSave(setting, change),
    );

  // Reset wins over every save made before it and loses to every edit made
  // after it: the clear goes out once a save already sent has settled (or it
  // could land after the clear and write the override back), and an editor
  // reopened meanwhile queues its edits behind the clear, built on the value
  // the device inherits once its override is gone.
  const handleReset = () => {
    draft.clear(
      () => Promise.resolve(onReset(setting)),
      () => inherited,
    );
    onClose();
  };

  // Eyebrow gives admin context that the player panel lacks: which user +
  // device + profile the override is being scoped to.
  const profileLabel =
    setting.profile_name?.trim() ||
    setting.profile_id ||
    t("web.admin.common.subtitleAppearanceDialog.defaultProfile");
  const deviceLabel =
    setting.device_name?.trim() || t("web.admin.common.subtitleAppearanceDialog.unnamedDevice");
  const eyebrow = `${profileLabel} · ${deviceLabel}`;

  return (
    <SubtitleAppearancePanelView
      open
      value={draft.value}
      onChange={handleChange}
      place={draft.place}
      onPlaceChange={canMove ? (next) => handleChange({ place: next }) : undefined}
      onClose={() => {
        draft.flush();
        onClose();
      }}
      canReset={isOverride}
      onReset={handleReset}
      resetLabel={t("web.admin.common.subtitleAppearanceDialog.resetOverride")}
      eyebrow={eyebrow}
      status={
        draft.saving
          ? t("web.admin.common.subtitleAppearanceDialog.saving")
          : isOverride
            ? t("web.admin.common.subtitleAppearanceDialog.savedAutomatically")
            : t("web.admin.common.subtitleAppearanceDialog.createsOverride")
      }
    />
  );
}
