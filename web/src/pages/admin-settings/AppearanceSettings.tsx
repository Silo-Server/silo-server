import { useMemo, useState } from "react";
import { AlertTriangle, Check, ImageIcon, RotateCcw } from "lucide-react";

import { BrandingAssetField } from "@/components/admin/BrandingAssetField";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import {
  OverlayPreviewCard,
  type OverlayPreviewVariant,
} from "@/components/overlays/OverlayPreviewCard";
import { OverlayPreviewVariantToggle } from "@/components/overlays/OverlayPreviewVariantToggle";
import { BadgeImagesControl } from "@/components/overlays/settings/BadgeImagesControl";
import { CustomOverlaysManager } from "./CustomOverlaysManager";
import { OverlayImageLibrary } from "@/components/overlays/settings/OverlayImageLibrary";
import { OverlayLookControls } from "@/components/overlays/settings/OverlayLookControls";
import { Button } from "@/components/ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { SettingsPageHeader } from "@/components/settings/SettingsPageHeader";
import { SettingsSubheading } from "@/components/settings/SettingsSubheading";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useBranding } from "@/hooks/useBranding";
import { useT } from "@/i18n";
import { useRestartKeys } from "@/hooks/useRestartKeys";
import { useShownRatingSources } from "@/hooks/queries/ratingsCapability";
import { useSettingsForm } from "@/hooks/useSettingsForm";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { useEffectiveSettings } from "@/hooks/queries/settingValues";
import {
  buildDefaultPrefs,
  CATEGORY_META,
  OVERLAY_CATEGORIES,
  OVERLAY_REGISTRY,
  isOverlayOffered,
  POSITION_OPTIONS,
  parseOverlayPrefs,
  serializeOverlayPrefs,
  type CardOverlayPrefs,
  type OverlayId,
  type OverlayPosition,
} from "@/lib/overlays";
import { adminDefaultServerKey } from "@/lib/settingsAdminDefaults";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { settingLabel } from "@/lib/settingsText";
import { parseCardPresentation } from "@/lib/uiCustomization";
import { cn } from "@/lib/utils";
import { FieldGroup } from "./FieldGroup";
import { SaveBar } from "@/components/SaveBar";
import { SettingField, SettingFieldRow } from "./SettingField";

const IMAGE_ACCEPT = "image/png,image/jpeg,image/webp";
const FAVICON_ACCEPT =
  "image/png,image/x-icon,image/vnd.microsoft.icon,image/svg+xml,image/webp,.ico";

const ACCENT_PRESETS = [
  "#4f46e5",
  "#0ea5e9",
  "#10b981",
  "#f59e0b",
  "#ef4444",
  "#ec4899",
  "#8b5cf6",
  "#64748b",
];

const ACCENT_KEY = "branding.accent_color";
const OVERLAYS_ENABLED_KEY = "overlays.enabled";
const OVERLAY_DEFAULTS_KEY = "defaults.card_overlays";
/**
 * The server-wide default for ui.title_art, which its manifest definition marks
 * admin_default. Unset means the contract default; viewers who chose their own
 * keep it.
 */
const TITLE_ART_DEFAULT_KEY = adminDefaultServerKey(SETTING_KEYS.UI_TITLE_ART);
const TITLE_ART = SETTING_DEFINITIONS[SETTING_KEYS.UI_TITLE_ART];

/**
 * Every appearance key the page stages, saved as one batch by the shared
 * SaveBar. Asset uploads keep their own upload/delete mutations because a file
 * picker has no draft to batch.
 *
 * Server name and login subtitle deliberately live on the General page: they are
 * server identity, not look and feel.
 */
const OVERLAY_KEYS = [OVERLAYS_ENABLED_KEY, OVERLAY_DEFAULTS_KEY];
const TITLE_ART_KEYS = [TITLE_ART_DEFAULT_KEY];
const KEYS = [ACCENT_KEY, ...OVERLAY_KEYS, ...TITLE_ART_KEYS];

/**
 * Silo's built-in overlay configuration, derived from the registry's own
 * per-overlay defaults rather than copied out into a literal here, so an
 * overlay added to the registry is covered without touching this page.
 */
const BUILT_IN_OVERLAY_DEFAULTS = serializeOverlayPrefs(buildDefaultPrefs());

export default function AppearanceSettings() {
  const t = useT();
  const form = useSettingsForm({ keys: useMemo(() => KEYS, []) });
  const branding = useBranding();
  const restartKeys = useRestartKeys();
  const shownRatingSources = useShownRatingSources();
  const { images, imageUploadsAvailable, supportsStyles, supportsCustomOverlays } =
    useOverlayPrefs();
  // Poster size is each profile's own choice with no server default, so the
  // preview draws at the administrator's. Admin pages sit outside the
  // provider that resolves it for the app, so it is read here.
  const presentationQuery = useEffectiveSettings({ keys: [SETTING_KEYS.UI_CARD_PRESENTATION] });
  const { poster_size: posterSize } = parseCardPresentation(
    presentationQuery.data?.[SETTING_KEYS.UI_CARD_PRESENTATION]?.value,
  );

  const [confirmRestoreOverlaysOpen, setConfirmRestoreOverlaysOpen] = useState(false);
  // Which sample the badge preview stands in for. View state only — show-only
  // overlays (network, show status) are otherwise impossible to see here.
  const [previewVariant, setPreviewVariant] = useState<OverlayPreviewVariant>("movie");

  const accentColor = form.getValue(ACCENT_KEY);
  const customAccentActive =
    Boolean(accentColor) &&
    !ACCENT_PRESETS.some((hex) => hex.toLowerCase() === accentColor.toLowerCase());

  // s3.public_bucket is not staged here, but getValue falls back to the full
  // settings response so the uploads can still be gated on it.
  const s3Configured = Boolean(form.getValue("s3.public_bucket"));
  const assetStorageAvailable = branding.storageAvailable;

  const overlaysEnabled = form.getValue(OVERLAYS_ENABLED_KEY) !== "false";
  const overlayPrefs = parseOverlayPrefs(
    form.getValue(OVERLAY_DEFAULTS_KEY) || BUILT_IN_OVERLAY_DEFAULTS,
  );
  const overlayDefaultsAreBuiltIn =
    serializeOverlayPrefs(overlayPrefs) === BUILT_IN_OVERLAY_DEFAULTS;

  const setOverlayPrefs = (next: CardOverlayPrefs) =>
    form.setValue(OVERLAY_DEFAULTS_KEY, serializeOverlayPrefs(next));

  const updateOverlayItem = (
    id: OverlayId,
    patch: Partial<CardOverlayPrefs["items"][OverlayId]>,
  ) => {
    setOverlayPrefs({
      ...overlayPrefs,
      items: { ...overlayPrefs.items, [id]: { ...overlayPrefs.items[id], ...patch } },
    });
  };

  // Restoring stages the built-in document like any other edit rather than
  // writing it: the admin still confirms the whole batch through the SaveBar,
  // and Discard puts the previous defaults back.
  const restoreOverlayDefaults = () => {
    setConfirmRestoreOverlaysOpen(false);
    form.setValue(OVERLAY_DEFAULTS_KEY, BUILT_IN_OVERLAY_DEFAULTS);
  };

  const allRestart = (keys: string[]) => keys.every((key) => restartKeys.has(key));

  if (form.isLoading) return <div>{t("web.admin.settings.appearance.loading")}</div>;

  return (
    <div className="flex h-full flex-col">
      <SettingsPageHeader title={t("web.admin.settings.appearance.title")} />

      <div className="flex-1 space-y-5">
        <FieldGroup label={t("web.admin.settings.appearance.logos.group")}>
          {!assetStorageAvailable && (
            <div className="mt-3 flex items-start gap-3 rounded-xl border border-amber-500/20 bg-amber-500/5 p-3">
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
              <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
                {s3Configured
                  ? t("web.admin.settings.appearance.logos.restartForUploads")
                  : t("web.admin.settings.appearance.logos.storageNeeded", {
                      b: (chunks) => <span className="text-foreground font-medium">{chunks}</span>,
                    })}
              </p>
            </div>
          )}

          <div className="space-y-2 py-3.5">
            <BrandingAssetField
              label={t("web.admin.settings.appearance.logos.wordmark.label")}
              description={t("web.admin.settings.appearance.logos.wordmark.description")}
              kind="wordmark"
              currentUrl={branding.wordmarkUrl}
              accept={IMAGE_ACCEPT}
              enabled={assetStorageAvailable}
              preview="wide"
            />
            <BrandingAssetField
              label={t("web.admin.settings.appearance.logos.mark.label")}
              description={t("web.admin.settings.appearance.logos.mark.description")}
              kind="mark"
              currentUrl={branding.markUrl}
              accept={IMAGE_ACCEPT}
              enabled={assetStorageAvailable}
              preview="square"
            />
            <BrandingAssetField
              label={t("web.admin.settings.appearance.logos.favicon.label")}
              description={t("web.admin.settings.appearance.logos.favicon.description")}
              kind="favicon"
              currentUrl={branding.faviconUrl}
              accept={FAVICON_ACCEPT}
              enabled={assetStorageAvailable}
              preview="square"
            />
            <BrandingAssetField
              label={t("web.admin.settings.appearance.logos.loginBackground.label")}
              description={t("web.admin.settings.appearance.logos.loginBackground.description")}
              kind="login_bg"
              currentUrl={branding.loginBgUrl}
              accept={IMAGE_ACCEPT}
              enabled={assetStorageAvailable}
              preview="wide"
            />
          </div>
        </FieldGroup>

        <FieldGroup
          label={t("web.admin.settings.appearance.colors.group")}
          restartAll={restartKeys.has(ACCENT_KEY)}
        >
          <SettingFieldRow
            label={t("web.admin.settings.appearance.colors.accent.label")}
            description={t("web.admin.settings.appearance.colors.accent.description")}
          >
            <div className="flex flex-wrap items-center justify-end gap-2 sm:max-w-[300px]">
              {/* Exactly one control in this row is always marked selected:
                  the Default swatch when no accent is stored, the matching
                  preset when one is, or the Custom chip when the stored hex
                  matches no preset. */}
              <button
                type="button"
                onClick={() => form.setValue(ACCENT_KEY, "")}
                aria-label={t("web.admin.settings.appearance.colors.accent.useDefault")}
                aria-pressed={!accentColor}
                title={t("web.admin.settings.appearance.colors.accent.themeDefault")}
                className={cn(
                  "bg-muted text-muted-foreground relative grid h-8 w-8 place-items-center rounded-full border transition-transform hover:scale-110",
                  !accentColor
                    ? "border-foreground ring-foreground ring-offset-background ring-2 ring-offset-2"
                    : "border-border",
                )}
              >
                <RotateCcw className="h-3.5 w-3.5" />
              </button>
              {ACCENT_PRESETS.map((hex) => {
                const selected = accentColor.toLowerCase() === hex.toLowerCase();
                return (
                  <button
                    key={hex}
                    type="button"
                    onClick={() => form.setValue(ACCENT_KEY, hex)}
                    aria-label={t("web.admin.settings.appearance.colors.accent.usePreset", { hex })}
                    aria-pressed={selected}
                    className={cn(
                      "relative h-8 w-8 rounded-full border transition-transform hover:scale-110",
                      selected
                        ? "border-foreground ring-foreground ring-offset-background ring-2 ring-offset-2"
                        : "border-border",
                    )}
                    style={{ backgroundColor: hex }}
                  >
                    {selected && (
                      <Check className="absolute inset-0 m-auto h-4 w-4 text-white drop-shadow" />
                    )}
                  </button>
                );
              })}
              <label
                className={cn(
                  "inline-flex h-8 cursor-pointer items-center gap-2 rounded-lg border px-2.5 text-xs font-medium",
                  customAccentActive
                    ? "border-foreground ring-foreground ring-offset-background ring-1 ring-offset-1"
                    : "border-border",
                )}
              >
                <input
                  type="color"
                  aria-label={t("web.admin.settings.appearance.colors.accent.customLabel")}
                  value={accentColor || "#4f46e5"}
                  onChange={(e) => form.setValue(ACCENT_KEY, e.target.value)}
                  className="h-5 w-5 cursor-pointer border-0 bg-transparent p-0"
                />
                {t("web.admin.settings.appearance.colors.accent.custom")}
                {customAccentActive && <Check className="h-3.5 w-3.5" />}
              </label>
            </div>
          </SettingFieldRow>
        </FieldGroup>

        <FieldGroup
          label={t("web.admin.settings.appearance.overlays.group")}
          restartAll={allRestart(OVERLAY_KEYS)}
          actions={
            <button
              type="button"
              onClick={() => setConfirmRestoreOverlaysOpen(true)}
              disabled={overlayDefaultsAreBuiltIn}
              className="text-muted-foreground hover:text-destructive -mx-1.5 inline-flex items-center gap-1.5 rounded-md px-1.5 text-xs font-medium transition-colors disabled:pointer-events-none disabled:opacity-40"
            >
              <RotateCcw className="h-3 w-3" aria-hidden="true" />
              {t("web.admin.settings.appearance.overlays.restoreDefaults")}
            </button>
          }
        >
          <SettingField
            label={t("web.admin.settings.appearance.overlays.enabled.label")}
            description={t("web.admin.settings.appearance.overlays.enabled.description")}
            type="toggle"
            value={form.getValue(OVERLAYS_ENABLED_KEY) || "true"}
            onChange={(v) => form.setValue(OVERLAYS_ENABLED_KEY, v)}
            restartRequired={restartKeys.has(OVERLAYS_ENABLED_KEY)}
          />

          {/* Row and preview are one list child so the hairline falls after
              the pair, not between them. The preview gets a full-width framed
              strip instead of squatting in the row's control column. */}
          <div
            inert={!overlaysEnabled}
            className={overlaysEnabled ? undefined : "pointer-events-none opacity-50"}
          >
            <div className="space-y-2 py-4">
              <p className="text-sm font-medium">
                {t("web.admin.settings.appearance.overlays.style.label")}
              </p>
              <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
                {t("web.admin.settings.appearance.overlays.style.description")}
              </p>
              <OverlayLookControls
                prefs={overlayPrefs}
                onChange={setOverlayPrefs}
                supportsStyles={supportsStyles}
              />
            </div>
            <div className="border-border/70 bg-foreground/[0.02] mb-4 rounded-xl border p-3">
              <div className="flex items-center justify-between gap-3 px-1">
                <span className="text-muted-foreground text-xs font-medium tracking-wide uppercase">
                  {t("web.admin.settings.appearance.overlays.preview")}
                </span>
                <OverlayPreviewVariantToggle value={previewVariant} onChange={setPreviewVariant} />
              </div>
              <div className="mt-3 flex justify-center pb-1">
                <OverlayPreviewCard
                  prefs={overlayPrefs}
                  posterSize={posterSize}
                  variant={previewVariant}
                />
              </div>
            </div>
          </div>

          <div
            inert={!overlaysEnabled}
            className={cn(overlaysEnabled ? "" : "pointer-events-none opacity-50")}
          >
            {OVERLAY_CATEGORIES.map((category) => {
              const overlays = OVERLAY_REGISTRY.filter(
                (d) => d.category === category && isOverlayOffered(d, shownRatingSources),
              );
              if (overlays.length === 0) return null;
              return (
                <div key={category} className="min-w-0">
                  <SettingsSubheading>{CATEGORY_META[category].title}</SettingsSubheading>
                  <div className="settings-field-list">
                    {overlays.map((def) => {
                      const config = overlayPrefs.items[def.id];
                      return (
                        <SettingFieldRow
                          key={def.id}
                          label={def.label}
                          description={def.description}
                        >
                          <Select
                            value={config.position}
                            disabled={!config.enabled}
                            onValueChange={(pos) =>
                              updateOverlayItem(def.id, { position: pos as OverlayPosition })
                            }
                          >
                            <SelectTrigger
                              className="min-w-[140px]"
                              aria-label={t("web.admin.settings.appearance.overlays.position", {
                                label: def.label,
                              })}
                            >
                              <SelectValue />
                            </SelectTrigger>
                            <SelectContent>
                              {POSITION_OPTIONS.map((opt) => (
                                <SelectItem key={opt.value} value={opt.value}>
                                  {opt.label}
                                </SelectItem>
                              ))}
                            </SelectContent>
                          </Select>
                          {supportsStyles &&
                          (images.length > 0 || config.image || config.valueImages) ? (
                            <Popover>
                              <PopoverTrigger asChild>
                                <Button
                                  type="button"
                                  variant="ghost"
                                  size="icon"
                                  disabled={!config.enabled}
                                  aria-label={t("web.admin.settings.appearance.overlays.images", {
                                    label: def.label,
                                  })}
                                  className={cn(
                                    (config.image || config.valueImages) && "text-primary",
                                  )}
                                >
                                  <ImageIcon className="h-4 w-4" aria-hidden="true" />
                                </Button>
                              </PopoverTrigger>
                              <PopoverContent align="end" className="w-80 p-4">
                                <BadgeImagesControl
                                  def={def}
                                  config={config}
                                  images={images}
                                  onChange={(patch) => updateOverlayItem(def.id, patch)}
                                />
                              </PopoverContent>
                            </Popover>
                          ) : null}
                          <Switch
                            checked={config.enabled}
                            aria-label={t("web.admin.settings.appearance.overlays.show", {
                              label: def.label,
                            })}
                            onCheckedChange={(checked) =>
                              updateOverlayItem(def.id, { enabled: checked })
                            }
                          />
                        </SettingFieldRow>
                      );
                    })}
                  </div>
                </div>
              );
            })}
          </div>
        </FieldGroup>

        {supportsStyles ? (
          <FieldGroup label={t("web.admin.settings.appearance.badgeImages.group")}>
            <OverlayImageLibrary images={images} uploadsAvailable={imageUploadsAvailable} />
          </FieldGroup>
        ) : null}

        {supportsCustomOverlays ? (
          <FieldGroup label={t("web.admin.settings.appearance.customOverlays.group")}>
            <CustomOverlaysManager />
          </FieldGroup>
        ) : null}

        <FieldGroup
          label={t("web.admin.settings.appearance.titlePages.group")}
          restartAll={allRestart(TITLE_ART_KEYS)}
        >
          <SettingField
            label={settingLabel(TITLE_ART)}
            description={t("web.admin.settings.appearance.titlePages.titleArt.description")}
            type="toggle"
            value={form.getValue(TITLE_ART_DEFAULT_KEY) || String(TITLE_ART.defaultValue)}
            onChange={(v) => form.setValue(TITLE_ART_DEFAULT_KEY, v)}
            restartRequired={restartKeys.has(TITLE_ART_DEFAULT_KEY)}
          />
        </FieldGroup>
      </div>

      <ConfirmDialog
        open={confirmRestoreOverlaysOpen}
        onOpenChange={setConfirmRestoreOverlaysOpen}
        title={t("web.admin.settings.appearance.restoreDialog.title")}
        description={t("web.admin.settings.appearance.restoreDialog.description")}
        confirmLabel={t("web.admin.settings.appearance.restoreDialog.confirm")}
        variant="destructive"
        onConfirm={restoreOverlayDefaults}
      />

      <SaveBar
        dirtyCount={form.dirtyCount}
        onSave={form.save}
        onDiscard={form.discard}
        isSaving={form.isSaving}
      />
    </div>
  );
}
