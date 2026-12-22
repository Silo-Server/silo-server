import { useId, useState } from "react";
import { Check, SlidersHorizontal } from "lucide-react";
import { toast } from "sonner";

import { StaleApiRequestContextError } from "@/api/client";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { SettingRow } from "@/components/settings/SettingRow";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { SettingsSubheading } from "@/components/settings/SettingsSubheading";
import { BadgeImagesControl } from "@/components/overlays/settings/BadgeImagesControl";
import { OverlayLookControls } from "@/components/overlays/settings/OverlayLookControls";
import {
  Accordion,
  AccordionContent,
  AccordionItem,
  AccordionTrigger,
} from "@/components/ui/accordion";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Switch } from "@/components/ui/switch";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { useProfileDefaultWriter } from "@/hooks/queries/profileDefaults";
import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSettingsCapabilities,
} from "@/hooks/queries/settingValues";
import { toastSettingWriteError } from "@/hooks/queries/settingWriteOffline";
import { useShownRatingSources } from "@/hooks/queries/ratingsCapability";
import { useT, type MessageKey } from "@/i18n";
import type { EnabledCardQuickActionMode } from "@/lib/cardQuickActions";
import {
  ACCENT_PALETTE,
  CATEGORY_GROUPS,
  getOverlayDef,
  getPreset,
  isOverlayOffered,
  overlaySuppressedBy,
  OVERLAY_REGISTRY,
  POSITION_OPTIONS,
  readableTextOn,
  resolveCustomOverlayConfig,
  type CustomCardOverlayPrefs,
  type CustomOverlayDefinition,
  type CustomOverlayItemOverride,
  type OverlayDef,
  type OverlayImage,
  type OverlayItemConfig,
  type OverlayPosition,
} from "@/lib/overlays";
import { SETTING_DEFINITIONS, SETTING_KEYS } from "@/lib/settingsContract";
import { settingDescription, settingLabel } from "@/lib/settingsText";
import { cn } from "@/lib/utils";

import { ChoiceButtons } from "@/components/settings/ChoiceButtons";
import { ResetButton } from "./ResetButton";

type ShortcutChoice = "off" | EnabledCardQuickActionMode;

const SHORTCUT_CHOICES: readonly { value: ShortcutChoice; labelKey: MessageKey }[] = [
  { value: "off", labelKey: "web.settings.cardOverlay.shortcutOff" },
  { value: "watched", labelKey: "web.settings.cardOverlay.shortcutWatched" },
  { value: "favorites", labelKey: "web.settings.cardOverlay.shortcutFavorite" },
  { value: "both", labelKey: "web.settings.cardOverlay.shortcutBoth" },
];

// Positions on the poster artwork, which doesn't mirror (CardOverlays.tsx).
/* eslint-disable silo/no-physical-direction -- places on the artwork, not the layout */
const POSITION_CLASSES: Record<OverlayPosition, string> = {
  "top-left": "top-1 left-1 h-4 w-7",
  "left-edge": "top-1/2 left-0 h-7 w-3 -translate-y-1/2 rounded-l-none",
  "right-edge": "top-1/2 right-0 h-7 w-3 -translate-y-1/2 rounded-r-none",
  "bottom-left": "bottom-1 left-1 h-4 w-7",
  "bottom-right": "bottom-1 right-1 h-4 w-7",
};
/* eslint-enable silo/no-physical-direction -- end of the artwork positions */

interface BadgeAdjustProps {
  label: string;
  config: OverlayItemConfig;
  accentOverride: string | undefined;
  showIcon?: boolean;
  imageDef: Pick<OverlayDef, "label" | "getValueKey" | "valueKeySuggestions">;
  shortcutsOn: boolean;
  images: readonly OverlayImage[];
  supportsStyles: boolean;
  onChange: (next: Partial<OverlayItemConfig>) => void;
}

/** Where one badge sits, its color, its icon, and its images, behind one button. */
function BadgeAdjust({
  label,
  config,
  accentOverride,
  showIcon,
  imageDef,
  shortcutsOn,
  images,
  supportsStyles,
  onChange,
}: BadgeAdjustProps) {
  const t = useT();
  const iconSwitchId = useId();

  return (
    <Popover>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          className="text-muted-foreground hover:text-foreground"
          aria-label={t("web.settings.cardOverlay.adjustLabel", { badge: label })}
        >
          <SlidersHorizontal className="h-4 w-4" aria-hidden="true" />
          <span className="hidden sm:inline">{t("web.settings.cardOverlay.adjust")}</span>
        </Button>
      </PopoverTrigger>
      <PopoverContent align="end" className="max-h-[80vh] w-80 space-y-4 overflow-y-auto p-4">
        <p className="text-sm font-semibold">{label}</p>

        <div className="flex items-start gap-4">
          <div
            role="radiogroup"
            aria-label={t("web.settings.cardOverlay.position")}
            className="bg-muted/50 border-border/70 relative aspect-[2/3] w-20 shrink-0 rounded-md border"
          >
            {/* The top-right corner is the watch-status indicator's. It and the
                unselected markers are outlined in --input, the theme's 3:1 control
                edge; only the selected marker is filled, so any accent stands out. */}
            <span
              aria-hidden="true"
              // eslint-disable-next-line silo/no-physical-direction -- a corner of the artwork
              className="border-input absolute top-1 right-1 h-3.5 w-3.5 rounded-full border border-dashed"
            />
            {POSITION_OPTIONS.map((option) => {
              const active = config.position === option.value;
              return (
                <button
                  key={option.value}
                  type="button"
                  role="radio"
                  aria-checked={active}
                  aria-label={option.label}
                  title={option.label}
                  onClick={() => onChange({ position: option.value })}
                  className={cn(
                    "focus-visible:ring-ring absolute rounded-sm transition-colors focus-visible:ring-2 focus-visible:outline-none",
                    POSITION_CLASSES[option.value],
                    active ? "bg-primary" : "border-input hover:border-muted-foreground border",
                  )}
                />
              );
            })}
          </div>
          <div className="space-y-1">
            <p className="text-sm font-medium">{t("web.settings.cardOverlay.position")}</p>
            <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
              {t("web.settings.cardOverlay.positionHint")}
            </p>
            {shortcutsOn && config.position.startsWith("bottom") ? (
              <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">
                {t("web.settings.cardOverlay.positionShortcutsHint")}
              </p>
            ) : null}
          </div>
        </div>

        <div className="space-y-2">
          <p className="text-sm font-medium">{t("web.settings.cardOverlay.color")}</p>
          <div
            className="flex flex-wrap gap-1.5"
            role="radiogroup"
            aria-label={t("web.settings.cardOverlay.color")}
          >
            <button
              type="button"
              role="radio"
              aria-checked={!accentOverride}
              onClick={() => onChange({ accentColor: undefined })}
              className={cn(
                "border-border text-muted-foreground hover:text-foreground focus-visible:ring-ring h-7 rounded-full border px-2.5 text-xs font-medium focus-visible:ring-2 focus-visible:outline-none",
                !accentOverride && "border-primary text-foreground",
              )}
            >
              {t("web.settings.cardOverlay.colorDefault")}
            </button>
            {ACCENT_PALETTE.map((swatch) => (
              <button
                key={swatch.value}
                type="button"
                role="radio"
                aria-checked={accentOverride === swatch.value}
                aria-label={swatch.label}
                title={swatch.label}
                onClick={() => onChange({ accentColor: swatch.value })}
                className="border-border/40 focus-visible:ring-ring relative h-7 w-7 rounded-full border focus-visible:ring-2 focus-visible:outline-none"
                style={{ background: swatch.value }}
              >
                {accentOverride === swatch.value ? (
                  <Check
                    aria-hidden="true"
                    className="absolute inset-0 m-auto h-3.5 w-3.5"
                    style={{ color: readableTextOn(swatch.value) }}
                  />
                ) : null}
              </button>
            ))}
          </div>
        </div>

        {showIcon !== undefined ? (
          <div className="flex items-center justify-between gap-3">
            <Label htmlFor={iconSwitchId} className="text-sm font-medium">
              {t("web.settings.cardOverlay.showIcon")}
            </Label>
            <Switch
              id={iconSwitchId}
              checked={showIcon}
              onCheckedChange={(checked) => onChange({ showIcon: checked })}
            />
          </div>
        ) : null}

        {/* Shown while the badge still names an image, even one since
            deleted, so the reference can be cleared. */}
        {supportsStyles && (images.length > 0 || config.image || config.valueImages) ? (
          <BadgeImagesControl def={imageDef} config={config} images={images} onChange={onChange} />
        ) : null}
      </PopoverContent>
    </Popover>
  );
}

interface BadgeRowProps extends BadgeAdjustProps {
  description?: string;
  hint?: string;
}

function BadgeRow({ description, hint, ...adjust }: BadgeRowProps) {
  const switchId = useId();

  return (
    <div className="border-border/50 flex items-center gap-3 border-t py-3 first:border-t-0">
      <div className="min-w-0 flex-1 space-y-0.5">
        <Label htmlFor={switchId} className="text-sm font-medium">
          {adjust.label}
        </Label>
        {description ? (
          <p className="text-muted-foreground text-[0.8125rem] leading-relaxed">{description}</p>
        ) : null}
        {hint ? <p className="text-muted-foreground text-[0.8125rem] italic">{hint}</p> : null}
      </div>
      {adjust.config.enabled ? <BadgeAdjust {...adjust} /> : null}
      <Switch
        id={switchId}
        checked={adjust.config.enabled}
        onCheckedChange={(checked) => adjust.onChange({ enabled: checked })}
      />
    </div>
  );
}

function patchCustomOverlayOverride(
  def: CustomOverlayDefinition,
  override: CustomOverlayItemOverride | undefined,
  patch: Partial<OverlayItemConfig>,
): CustomOverlayItemOverride {
  const next: CustomOverlayItemOverride = { ...override };
  if ("enabled" in patch) next.enabled = patch.enabled;
  if ("position" in patch) next.position = patch.position;
  if ("accentColor" in patch) {
    if (patch.accentColor === undefined) delete next.accentColor;
    else next.accentColor = patch.accentColor;
  }
  if ("image" in patch) {
    if (patch.image === undefined) {
      // When the server defines a default image, null hides it for this profile.
      if (def.image) next.image = null;
      else delete next.image;
    } else {
      next.image = patch.image;
    }
  }
  if ("valueImages" in patch) {
    if (patch.valueImages === undefined) {
      if (def.value_images && Object.keys(def.value_images).length > 0) next.valueImages = {};
      else delete next.valueImages;
    } else {
      next.valueImages = patch.valueImages;
    }
  }
  return next;
}

const UNSTARTED_COUNTS_KEY = SETTING_KEYS.UI_CARD_UNSTARTED_EPISODE_COUNTS;

/**
 * The opt-in for episode counts on posters of series and seasons the profile
 * hasn't started. The count sits in the watch-status corner, not a badge, so
 * the switch stays visible while badges are off. Hidden against a server whose
 * manifest predates it.
 */
function UnstartedEpisodeCountsRow() {
  const t = useT();
  const capabilities = useSettingsCapabilities();
  const isSupported = settingsCapabilitiesSupportKey(capabilities.data, UNSTARTED_COUNTS_KEY);
  const { data: effective, isError } = useEffectiveSettings({
    keys: [UNSTARTED_COUNTS_KEY],
    enabled: isSupported,
  });
  const { save, isSaving } = useProfileDefaultWriter(effective);
  if (!isSupported) return null;

  const definition = SETTING_DEFINITIONS[UNSTARTED_COUNTS_KEY];
  // No switch until the saved value is known: a pending or failed first read
  // must not show the default as if it were the profile's choice. A failed
  // refetch keeps the switch on the value already read, but that value may be
  // out of date (after a save whose re-read failed it is the old one), so the
  // row says the read failed. The effective endpoint resolves an unset key to
  // the contract default.
  const value = effective?.[UNSTARTED_COUNTS_KEY]?.value;
  const known = typeof value === "boolean";
  return (
    <SettingRow
      label={settingLabel(definition)}
      description={
        isError
          ? t("web.settings.cardOverlay.unstartedCountsLoadFailed")
          : settingDescription(definition)
      }
      control={(id) =>
        known ? (
          <Switch
            id={id}
            checked={value}
            disabled={isSaving}
            onCheckedChange={(next) =>
              save(UNSTARTED_COUNTS_KEY, next).catch((error: unknown) => {
                if (!(error instanceof StaleApiRequestContextError)) {
                  toastSettingWriteError(error, t("web.settings.cardOverlay.saveFailed"));
                }
              })
            }
          />
        ) : null
      }
    />
  );
}

/**
 * Shortcut buttons and badges on media cards. These preferences are
 * profile-wide and stored apart from the web card layout, so they render even
 * when that layout cannot be edited.
 */
export function CardOverlaySettings({ onShortcutsPicked }: { onShortcutsPicked?: () => void }) {
  const t = useT();
  const shownRatingSources = useShownRatingSources();
  const {
    editablePrefs,
    customOverlays,
    customPrefs,
    setCustomPrefs,
    supportsCustomOverlays,
    images,
    supportsStyles,
    setPrefs,
    quickActionPreference,
    setQuickActionMode,
    quickActionsEnabled,
    setQuickActionsEnabled,
    overlaysEnabled,
    setOverlaysEnabled,
    resetPrefs,
    hasBadgeOverride,
    hasQuickActionOverride,
    isResetting,
    isLoading,
    isOverlaySupported,
  } = useOverlayPrefs();
  const [confirmBadgeResetOpen, setConfirmBadgeResetOpen] = useState(false);
  const badgesSwitchId = useId();

  // Removing the profile's stored values is what puts it back on the server
  // defaults for good: a copy of today's server values would freeze this
  // profile at them and ignore every later change the admin makes.
  const resetShortcuts = async () => {
    try {
      await resetPrefs("quickActions");
    } catch {
      toast.error(t("web.settings.cardOverlay.resetShortcutsFailed"));
    }
  };

  const resetBadges = async () => {
    try {
      await resetPrefs("badges");
      setConfirmBadgeResetOpen(false);
    } catch {
      toast.error(t("web.settings.cardOverlay.resetBadgesFailed"));
    }
  };

  const pickShortcuts = (next: ShortcutChoice) => {
    if (next === "off") {
      setQuickActionsEnabled(false);
      return;
    }
    if (!quickActionsEnabled) setQuickActionsEnabled(true);
    setQuickActionMode(next);
    onShortcutsPicked?.();
  };

  if (isLoading) return null;
  // The whole document, even while badges are off: the watch-status choice
  // lives in it too, and saving it must keep the badge choices intact.
  const displayPrefs = editablePrefs;
  const presetPreferIcon = getPreset(displayPrefs.preset).preferIcon;
  const countLabel = (on: number, total: number) =>
    on === 0
      ? t("web.settings.cardOverlay.noneOn")
      : t("web.settings.cardOverlay.someOn", { on, total });

  return (
    <>
      <SettingsGroup
        title={t("web.settings.cardOverlay.shortcutsTitle")}
        description={t("web.settings.cardOverlay.shortcutsDescription")}
        actions={
          hasQuickActionOverride ? (
            <ResetButton
              label={t("web.settings.cardOverlay.resetShortcuts")}
              disabled={isResetting}
              onClick={() => void resetShortcuts()}
            />
          ) : null
        }
      >
        <ChoiceButtons
          label={t("web.settings.cardOverlay.shortcutButtons")}
          hideLabel
          value={quickActionsEnabled ? quickActionPreference : "off"}
          options={SHORTCUT_CHOICES.map((choice) => ({
            value: choice.value,
            label: t(choice.labelKey),
          }))}
          onChange={pickShortcuts}
        />
      </SettingsGroup>

      <SettingsGroup
        title={t("web.settings.cardOverlay.badgesTitle")}
        description={t("web.settings.cardOverlay.badgesDescription")}
        actions={
          hasBadgeOverride ? (
            <ResetButton
              label={t("web.settings.cardOverlay.resetBadges")}
              disabled={isResetting}
              onClick={() => setConfirmBadgeResetOpen(true)}
            />
          ) : null
        }
      >
        <div className="flex items-center justify-between gap-3">
          <Label htmlFor={badgesSwitchId} className="text-sm font-medium">
            {t("web.settings.cardOverlay.showBadges")}
          </Label>
          <Switch
            id={badgesSwitchId}
            checked={overlaysEnabled}
            onCheckedChange={setOverlaysEnabled}
          />
        </div>

        <UnstartedEpisodeCountsRow />

        {overlaysEnabled ? (
          <>
            <div>
              <SettingsSubheading>{t("web.settings.cardOverlay.style")}</SettingsSubheading>
              <OverlayLookControls
                prefs={displayPrefs}
                onChange={setPrefs}
                supportsStyles={supportsStyles}
              />
            </div>
            {/* Folded by category, each saying how many are on, so the page
                stays short and the preview stays the main thing to look at. */}
            <Accordion type="multiple" className="border-border/50 border-t">
              {CATEGORY_GROUPS.map(({ category, title }) => {
                const overlays = OVERLAY_REGISTRY.filter(
                  (d) =>
                    d.category === category &&
                    isOverlaySupported(d.id) &&
                    isOverlayOffered(d, shownRatingSources),
                );
                if (overlays.length === 0) return null;
                const onCount = overlays.filter((d) => displayPrefs.items[d.id].enabled).length;
                return (
                  <AccordionItem key={category} value={category} className="border-border/50">
                    <AccordionTrigger className="items-center hover:no-underline">
                      <span className="flex-1">{title}</span>
                      <span className="text-muted-foreground text-xs font-normal tabular-nums">
                        {countLabel(onCount, overlays.length)}
                      </span>
                    </AccordionTrigger>
                    <AccordionContent className="pb-2">
                      {overlays.map((def) => {
                        const config = displayPrefs.items[def.id];
                        const suppressedBy = config.enabled
                          ? overlaySuppressedBy(def.id, displayPrefs)
                          : null;
                        const suppressor = suppressedBy ? getOverlayDef(suppressedBy) : undefined;
                        const hint = suppressedBy
                          ? t("web.settings.cardOverlay.suppressedHint", {
                              badge: suppressor ? (suppressor.shortLabel ?? suppressor.label) : "",
                            })
                          : def.availabilityNote;
                        return (
                          <BadgeRow
                            key={def.id}
                            label={def.label}
                            description={def.description}
                            hint={hint}
                            config={config}
                            accentOverride={config.accentColor}
                            showIcon={
                              def.iconCapable ? (config.showIcon ?? presetPreferIcon) : undefined
                            }
                            imageDef={def}
                            shortcutsOn={quickActionsEnabled}
                            images={images}
                            supportsStyles={supportsStyles}
                            onChange={(patch) =>
                              setPrefs({
                                ...displayPrefs,
                                items: {
                                  ...displayPrefs.items,
                                  [def.id]: { ...config, ...patch },
                                },
                              })
                            }
                          />
                        );
                      })}
                    </AccordionContent>
                  </AccordionItem>
                );
              })}
              {supportsCustomOverlays && customOverlays.length > 0 ? (
                <AccordionItem value="custom" className="border-border/50">
                  <AccordionTrigger className="items-center hover:no-underline">
                    <span className="flex-1">
                      {t("web.settings.overlays.category.custom.title")}
                    </span>
                    <span className="text-muted-foreground text-xs font-normal tabular-nums">
                      {countLabel(
                        customOverlays.filter(
                          (d) => resolveCustomOverlayConfig(d, customPrefs.items[d.id]).enabled,
                        ).length,
                        customOverlays.length,
                      )}
                    </span>
                  </AccordionTrigger>
                  <AccordionContent className="pb-2">
                    {customOverlays.map((def) => {
                      const override = customPrefs.items[def.id];
                      const config = resolveCustomOverlayConfig(def, override);
                      return (
                        <BadgeRow
                          key={def.id}
                          label={def.name}
                          description={def.description}
                          config={config}
                          accentOverride={override?.accentColor ?? undefined}
                          imageDef={{ label: def.name, getValueKey: () => null }}
                          shortcutsOn={quickActionsEnabled}
                          images={images}
                          supportsStyles={supportsStyles}
                          onChange={(patch) => {
                            const nextOverride = patchCustomOverlayOverride(def, override, patch);
                            const nextItems: CustomCardOverlayPrefs["items"] = {
                              ...customPrefs.items,
                            };
                            if (Object.keys(nextOverride).length === 0) delete nextItems[def.id];
                            else nextItems[def.id] = nextOverride;
                            setCustomPrefs({ ...customPrefs, items: nextItems });
                          }}
                        />
                      );
                    })}
                  </AccordionContent>
                </AccordionItem>
              ) : null}
            </Accordion>
          </>
        ) : null}
      </SettingsGroup>

      <ConfirmDialog
        open={confirmBadgeResetOpen}
        onOpenChange={setConfirmBadgeResetOpen}
        title={t("web.settings.cardOverlay.resetBadgesConfirmTitle")}
        description={t("web.settings.cardOverlay.resetBadgesConfirmDescription")}
        confirmLabel={t("web.settings.cardOverlay.resetBadges")}
        variant="destructive"
        isPending={isResetting}
        onConfirm={() => {
          void resetBadges();
        }}
      />
    </>
  );
}
