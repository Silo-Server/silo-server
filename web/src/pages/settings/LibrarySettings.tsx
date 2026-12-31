import { useEffect, useId, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import type { UserLibrary } from "@/api/types";
import { PageHeader } from "@/components/page/PageHeader";
import { Badge } from "@/components/ui/badge";
import { LanguageSelect } from "@/components/settings/LanguageSelect";
import { SettingRow } from "@/components/settings/SettingRow";
import { SettingsGroup } from "@/components/settings/SettingsGroup";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import {
  applyLibraryOrder,
  normalizeLibraryIDs,
  useAvailableUserLibraries,
  useLibraryDisplayPreferences,
} from "@/hooks/queries/libraries";
import {
  effectiveSettingsQueryKey,
  isSettingValueMissing,
  useClearSettingValue,
  useEffectiveSettings,
  useResetLibraryPlayback,
  useSetSettingValue,
} from "@/hooks/queries/settingValues";
import type { SettingIdentity } from "@/hooks/queries/settingValues";
import { useWithFallbackSubtitleLanguage } from "@/hooks/useFallbackSubtitleLanguage";
import { libraryTypeLabel } from "@/components/admin/libraries/libraryTypes";
import { useSortableAccessibility } from "@/hooks/useSortableAccessibility";
import { useT } from "@/i18n";
import { SETTING_DEFINITIONS, SETTING_KEYS, type SettingKey } from "@/lib/settingsContract";
import { settingLabel, settingUnsetLabel } from "@/lib/settingsText";
import {
  buildInheritedLanguageLabel,
  buildInheritedShowForcedSubtitlesLabel,
  buildInheritedSubtitleLanguageLabel,
  buildInheritedSubtitleModeLabel,
  buildLibraryPlaybackMutations,
  buildLibraryPlaybackSummaryFromState,
  createLibraryPlaybackEditorState,
  getProfileDefaultForcedSubtitlesHint,
  getProfileDefaultLanguageHint,
  getProfileDefaultSubtitleLanguageHint,
  getProfileDefaultSubtitleModeHint,
  hasLibraryPlaybackOverride,
  INHERIT_VALUE,
  LIBRARY_PLAYBACK_KEYS,
  libraryScope,
  type LibraryPlaybackEditorState,
  type LibraryPlaybackMutation,
  NONE_VALUE,
  subtitleModeOptions,
} from "./libraryPlaybackPreferences";
import { namedLanguageOptionsFor, type SettingOption } from "@/lib/languageOptions";
import { toast } from "sonner";
import { ChevronDown, ChevronRight, Eye, EyeOff, GripVertical, RotateCcw } from "lucide-react";
import {
  DndContext,
  DragOverlay,
  PointerSensor,
  KeyboardSensor,
  closestCenter,
  useSensor,
  useSensors,
} from "@dnd-kit/core";
import type { DragStartEvent, DragEndEvent } from "@dnd-kit/core";
import { SortableContext, verticalListSortingStrategy, arrayMove } from "@dnd-kit/sortable";
import { sortableKeyboardCoordinates } from "@dnd-kit/sortable";
import { CSS } from "@dnd-kit/utilities";
import { useMotionSafeOverlay, useMotionSafeSortable } from "@/hooks/useSortableList";
import { useMotionScrollBehavior } from "@/hooks/usePrefersReducedMotion";

function sortLibrariesByOrder(libraries: UserLibrary[], ids: number[]) {
  const selected = new Set(ids);
  return libraries.filter((library) => selected.has(library.id)).map((library) => library.id);
}

/** Both library page state keys are profile+device scoped in the contract. */
const DEVICE_SCOPE: SettingIdentity = { scope: "profile_device" };

/** Visibility and order are profile-wide in the contract (no device scope). */
const PROFILE_SCOPE: SettingIdentity = { scope: "profile" };

// The canonical DELETE answers 404 when nothing was stored at that scope,
// which for a reset flow means "already done", not a failure.
async function clearIgnoringUnset(clear: ReturnType<typeof useClearSettingValue>, key: SettingKey) {
  try {
    await clear.mutateAsync({ key, identity: DEVICE_SCOPE });
  } catch (error) {
    if (isSettingValueMissing(error)) {
      return;
    }
    throw error;
  }
}

function RememberLibraryPageStateSetting() {
  const t = useT();
  const { data: effective } = useEffectiveSettings({
    keys: [SETTING_KEYS.UI_REMEMBER_LIBRARY_PAGE_STATE],
  });
  const setValue = useSetSettingValue();
  const clearValue = useClearSettingValue();
  // Contract default is true; only an explicit false disables the feature.
  const rememberLibraryPages =
    effective?.[SETTING_KEYS.UI_REMEMBER_LIBRARY_PAGE_STATE]?.value !== false;
  const pending = setValue.isPending || clearValue.isPending;

  async function handleChange(checked: boolean) {
    try {
      if (checked) {
        // Clear the device override so the setting inherits its default again.
        await clearIgnoringUnset(clearValue, SETTING_KEYS.UI_REMEMBER_LIBRARY_PAGE_STATE);
      } else {
        // Turning the feature off also discards the state saved so far.
        await clearIgnoringUnset(clearValue, SETTING_KEYS.UI_LIBRARY_PAGE_STATE);
        await setValue.mutateAsync({
          key: SETTING_KEYS.UI_REMEMBER_LIBRARY_PAGE_STATE,
          value: false,
          identity: DEVICE_SCOPE,
        });
      }
      toast.success(t("web.settings.library.rememberPages.saved"));
    } catch {
      toast.error(t("web.settings.library.rememberPages.saveFailed"));
    }
  }

  return (
    <SettingRow
      label={t("web.settings.library.rememberPages.label")}
      description={t("web.settings.library.rememberPages.description")}
      control={(id) => (
        <Switch
          id={id}
          checked={rememberLibraryPages}
          disabled={pending}
          onCheckedChange={handleChange}
        />
      )}
    />
  );
}

function PlaybackField({
  label,
  value,
  disabled,
  hint,
  onChange,
  children,
}: {
  label: string;
  value: string;
  disabled?: boolean;
  hint?: string;
  onChange: (value: string) => void;
  children: ReactNode;
}) {
  const controlId = useId();

  return (
    <div className="flex flex-col gap-1.5">
      <Label htmlFor={controlId} className="text-muted-foreground text-xs font-medium">
        {label}
      </Label>
      <Select value={value} onValueChange={onChange} disabled={disabled}>
        <SelectTrigger id={controlId} className="w-full">
          <SelectValue />
        </SelectTrigger>
        <SelectContent>{children}</SelectContent>
      </Select>
      {hint && <p className="text-muted-foreground text-xs leading-tight">{hint}</p>}
    </div>
  );
}

/** PlaybackField for open language values, with the shared "Other…" entry. */
function LanguageField({
  label,
  value,
  options,
  disabled,
  hint,
  onChange,
  children,
}: {
  label: string;
  value: string;
  options: readonly SettingOption[];
  disabled?: boolean;
  hint?: string;
  onChange: (value: string) => void;
  children: ReactNode;
}) {
  const controlId = useId();

  return (
    <div className="flex flex-col gap-1.5">
      <Label htmlFor={controlId} className="text-muted-foreground text-xs font-medium">
        {label}
      </Label>
      <LanguageSelect
        id={controlId}
        value={value}
        options={options}
        disabled={disabled}
        className="w-full"
        onValueChange={onChange}
      >
        {children}
      </LanguageSelect>
      {hint && <p className="text-muted-foreground text-xs leading-tight">{hint}</p>}
    </div>
  );
}

function SortableLibraryCard({ id, children }: { id: number; children: React.ReactNode }) {
  const t = useT();
  const { attributes, listeners, setNodeRef, transform, transition, isDragging } =
    useMotionSafeSortable({
      id,
    });

  const style: React.CSSProperties = {
    transform: CSS.Transform.toString(transform),
    transition,
    opacity: isDragging ? 0.4 : 1,
  };

  return (
    <div ref={setNodeRef} style={style} className="flex gap-2">
      <button
        type="button"
        aria-label={t("web.settings.library.dragToReorder")}
        className="hover:bg-surface-hover mt-4 cursor-grab touch-none self-start rounded-md p-1 transition-colors"
        {...attributes}
        {...listeners}
      >
        <GripVertical className="text-muted-foreground h-4 w-4" />
      </button>
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

function LibraryCard({
  library,
  enabled,
  visibilityDisabled = false,
  profileDefaults,
  onToggleVisibility,
}: {
  library: UserLibrary;
  enabled: boolean;
  visibilityDisabled?: boolean;
  /** The values this library falls back to, for the "Profile default" hints. */
  profileDefaults: {
    audioLanguage: string | null;
    subtitleLanguage: string | null;
    fallbackSubtitleLanguage: string | null;
    subtitleMode: string;
    showForcedSubtitles: boolean;
  };
  onToggleVisibility: (checked: boolean) => void;
}) {
  const t = useT();
  const controlId = useId();
  // Resolved with this library in context, so each key reports whether the
  // answer came from the library's own row or from a wider scope.
  const playbackSettings = { keys: LIBRARY_PLAYBACK_KEYS, libraryIds: [library.id] };
  const { data: loadedSettings } = useEffectiveSettings(playbackSettings);
  const effective = useWithFallbackSubtitleLanguage(loadedSettings, { libraryIds: [library.id] });
  const setValue = useSetSettingValue();
  const clearValue = useClearSettingValue();
  const resetPlayback = useResetLibraryPlayback();
  const queryClient = useQueryClient();
  const [expanded, setExpanded] = useState(false);
  const [editorState, setEditorState] = useState(() => createLibraryPlaybackEditorState(effective));

  useEffect(() => {
    // Keep the inline editor aligned with the resolved values, which change on
    // a profile switch as well as after a save.
    setEditorState(createLibraryPlaybackEditorState(effective));
  }, [effective]);

  const playbackPending = setValue.isPending || clearValue.isPending || resetPlayback.isPending;
  const summaryText = buildLibraryPlaybackSummaryFromState(editorState);
  const hasOverride = hasLibraryPlaybackOverride(editorState);
  const audioLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE,
    editorState.audioLanguage === INHERIT_VALUE || editorState.audioLanguage === NONE_VALUE
      ? undefined
      : editorState.audioLanguage,
    effective?.[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE]?.suggested_values,
  );
  const subtitleLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE,
    editorState.subtitleLanguage === INHERIT_VALUE || editorState.subtitleLanguage === NONE_VALUE
      ? undefined
      : editorState.subtitleLanguage,
    effective?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.suggested_values,
  );

  const fallbackDefinition = SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE];
  const fallbackSupported =
    effective?.[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE] !== undefined;
  // Without a subtitle language, nothing uses the fallback. The library's own
  // answer names the one it inherits, except while its override is being cleared.
  const resolvedLanguage = effective?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE];
  const inheritedLanguage =
    resolvedLanguage && resolvedLanguage.source !== "profile_library"
      ? resolvedLanguage.value
      : profileDefaults.subtitleLanguage;
  const hasSubtitleLanguage =
    editorState.subtitleLanguage === INHERIT_VALUE
      ? !!inheritedLanguage
      : editorState.subtitleLanguage !== NONE_VALUE;
  const fallbackLanguageOptions = namedLanguageOptionsFor(
    SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE,
    editorState.fallbackSubtitleLanguage === INHERIT_VALUE ||
      editorState.fallbackSubtitleLanguage === NONE_VALUE
      ? undefined
      : editorState.fallbackSubtitleLanguage,
    effective?.[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE]?.suggested_values,
  );

  async function savePlaybackState(
    nextState: LibraryPlaybackEditorState,
    mutations: LibraryPlaybackMutation[],
  ) {
    setEditorState(nextState);
    const scope = libraryScope(library.id);

    try {
      for (const mutation of mutations) {
        if (mutation.value === undefined) {
          try {
            await clearValue.mutateAsync({ key: mutation.key, identity: scope });
          } catch (error) {
            // Nothing stored at this scope already inherits, which is the
            // state the clear asks for.
            if (!isSettingValueMissing(error)) throw error;
          }
          continue;
        }
        await setValue.mutateAsync({
          key: mutation.key,
          value: mutation.value,
          identity: scope,
        });
      }
      if (!hasLibraryPlaybackOverride(nextState)) {
        setExpanded(false);
      }
    } catch {
      setEditorState(editorState);
      toast.error(t("web.settings.library.playbackSaveFailed"));
    }
  }

  function handlePlaybackChange(field: keyof LibraryPlaybackEditorState, value: string) {
    const nextState = { ...editorState, [field]: value };
    void savePlaybackState(nextState, buildLibraryPlaybackMutations(nextState, editorState));
  }

  function handleReset() {
    // The editor follows the settings read back once the reset lands. If that
    // read failed, it still shows the overrides, which are gone.
    resetPlayback.mutate(library.id, {
      onSuccess: () => {
        const reread = queryClient.getQueryState(effectiveSettingsQueryKey(playbackSettings));
        if (reread?.status === "error") {
          setEditorState(createLibraryPlaybackEditorState(undefined));
        }
        setExpanded(false);
      },
      onError: () => toast.error(t("web.settings.library.playbackSaveFailed")),
    });
  }

  return (
    <div className="surface-panel overflow-hidden rounded-[1.5rem] border-0 transition-colors">
      <div className="flex flex-col gap-4 px-4 py-4 sm:px-5">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <span dir="auto" className="truncate text-sm font-medium">
              {library.name}
            </span>
            <Badge variant="outline" className="shrink-0 capitalize">
              {libraryTypeLabel(library.type)}
            </Badge>
            {hasOverride && (
              <Badge variant="secondary" className="shrink-0">
                {t("web.settings.value.custom")}
              </Badge>
            )}
          </div>
          <p className="text-muted-foreground mt-0.5 text-xs leading-relaxed">{summaryText}</p>
        </div>

        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            className="text-muted-foreground hover:text-foreground justify-start gap-1 self-start text-xs"
            onClick={() => setExpanded((current) => !current)}
          >
            {expanded ? (
              <ChevronDown className="size-3.5" />
            ) : (
              <ChevronRight className="size-3.5" />
            )}
            <span>
              {expanded
                ? t("web.settings.library.hideOverrides")
                : t("web.settings.library.editOverrides")}
            </span>
          </Button>
          <div className="surface-panel-subtle flex items-center justify-between rounded-[1rem] px-3 py-2 sm:min-w-[180px]">
            <Label htmlFor={controlId} className="text-xs font-medium">
              {t("web.settings.library.visibleInNavigation")}
            </Label>
            <Switch
              id={controlId}
              checked={enabled}
              disabled={visibilityDisabled}
              onCheckedChange={onToggleVisibility}
            />
          </div>
        </div>
      </div>

      {expanded && (
        <div className="border-border/50 bg-muted/20 border-t px-4 py-4 sm:px-5">
          <p className="text-muted-foreground mb-3 text-xs">
            {t("web.settings.library.overridesIntro")}
          </p>
          <div className="grid gap-4 sm:grid-cols-2">
            <LanguageField
              label={t("web.settings.library.spokenLanguage")}
              value={editorState.audioLanguage}
              options={audioLanguageOptions}
              disabled={playbackPending}
              hint={getProfileDefaultLanguageHint(profileDefaults.audioLanguage)}
              onChange={(value) => handlePlaybackChange("audioLanguage", value)}
            >
              <SelectItem value={INHERIT_VALUE}>
                {buildInheritedLanguageLabel(profileDefaults.audioLanguage ?? "")}
              </SelectItem>
              <SelectItem value={NONE_VALUE}>
                {settingUnsetLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE])}
              </SelectItem>
            </LanguageField>

            <LanguageField
              label={t("web.settings.library.subtitleLanguage")}
              value={editorState.subtitleLanguage}
              options={subtitleLanguageOptions}
              disabled={playbackPending}
              hint={getProfileDefaultSubtitleLanguageHint(profileDefaults.subtitleLanguage)}
              onChange={(value) => handlePlaybackChange("subtitleLanguage", value)}
            >
              <SelectItem value={INHERIT_VALUE}>
                {buildInheritedSubtitleLanguageLabel(profileDefaults.subtitleLanguage ?? "")}
              </SelectItem>
              <SelectItem value={NONE_VALUE}>
                {settingUnsetLabel(SETTING_DEFINITIONS[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE])}
              </SelectItem>
            </LanguageField>

            {fallbackSupported && (
              <LanguageField
                label={settingLabel(fallbackDefinition)}
                value={editorState.fallbackSubtitleLanguage}
                options={fallbackLanguageOptions}
                disabled={playbackPending || !hasSubtitleLanguage}
                hint={getProfileDefaultSubtitleLanguageHint(
                  profileDefaults.fallbackSubtitleLanguage,
                )}
                onChange={(value) => handlePlaybackChange("fallbackSubtitleLanguage", value)}
              >
                <SelectItem value={INHERIT_VALUE}>
                  {buildInheritedSubtitleLanguageLabel(
                    profileDefaults.fallbackSubtitleLanguage ?? "",
                  )}
                </SelectItem>
                <SelectItem value={NONE_VALUE}>{settingUnsetLabel(fallbackDefinition)}</SelectItem>
              </LanguageField>
            )}

            <PlaybackField
              label={t("web.settings.library.subtitleBehavior")}
              value={editorState.subtitleMode}
              disabled={playbackPending}
              hint={getProfileDefaultSubtitleModeHint(profileDefaults.subtitleMode)}
              onChange={(value) => handlePlaybackChange("subtitleMode", value)}
            >
              <SelectItem value={INHERIT_VALUE}>
                {buildInheritedSubtitleModeLabel(profileDefaults.subtitleMode)}
              </SelectItem>
              {subtitleModeOptions().map((mode) => (
                <SelectItem key={mode.value} value={mode.value}>
                  {mode.label}
                </SelectItem>
              ))}
            </PlaybackField>

            <PlaybackField
              label={t("web.settings.library.forcedSubtitles")}
              value={editorState.showForcedSubtitles}
              disabled={playbackPending}
              hint={getProfileDefaultForcedSubtitlesHint(profileDefaults.showForcedSubtitles)}
              onChange={(value) => handlePlaybackChange("showForcedSubtitles", value)}
            >
              <SelectItem value={INHERIT_VALUE}>
                {buildInheritedShowForcedSubtitlesLabel(profileDefaults.showForcedSubtitles)}
              </SelectItem>
              <SelectItem value="on">{t("web.settings.library.on")}</SelectItem>
              <SelectItem value="off">{t("web.settings.library.off")}</SelectItem>
            </PlaybackField>
          </div>

          {hasOverride && (
            <div className="mt-3 flex justify-end">
              <Button
                type="button"
                size="sm"
                variant="ghost"
                className="text-muted-foreground hover:text-foreground gap-1.5 text-xs"
                disabled={playbackPending}
                onClick={handleReset}
              >
                <RotateCcw className="size-3" />
                {t("web.settings.library.resetToProfileDefaults")}
              </Button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

export default function LibrarySettings() {
  const t = useT();
  // Hidden libraries stay listed so each keeps a switch to show it again.
  const { data: libraries, isLoading: librariesLoading } = useAvailableUserLibraries({
    includeHidden: true,
  });
  const {
    disabledLibraryIDs: savedDisabledLibraryIDs,
    libraryOrder: savedLibraryOrder,
    isLoading: libraryPrefsLoading,
  } = useLibraryDisplayPreferences();
  const { profile: currentProfile, isLoading: profileLoading } = useCurrentProfile();
  // Resolved with no library in context, so these are exactly the values a
  // library inherits when it holds no override of its own — which is what the
  // "Profile default" hints on each card have to name.
  const { data: loadedDefaults, isLoading: playbackPrefsLoading } = useEffectiveSettings({
    keys: LIBRARY_PLAYBACK_KEYS,
    enabled: !!currentProfile,
  });
  const profileDefaultSettings = useWithFallbackSubtitleLanguage(loadedDefaults);
  const setSetting = useSetSettingValue();
  const [disabledLibraryIDs, setDisabledLibraryIDs] = useState<number[]>([]);
  const [orderedLibraries, setOrderedLibraries] = useState<UserLibrary[]>([]);
  const [activeId, setActiveId] = useState<number | null>(null);
  const scrollBehavior = useMotionScrollBehavior();
  const sensors = useSensors(
    useSensor(PointerSensor, { activationConstraint: { distance: 5 } }),
    useSensor(KeyboardSensor, {
      coordinateGetter: sortableKeyboardCoordinates,
      scrollBehavior,
    }),
  );
  const overlayMotion = useMotionSafeOverlay();

  useEffect(() => {
    // Keep the editable local order in sync with the latest saved setting.
    // This supports optimistic updates and rollback without changing behavior.
    // eslint-disable-next-line react-hooks/set-state-in-effect -- mirrors the saved setting into editable state
    setDisabledLibraryIDs(
      libraries
        ? sortLibrariesByOrder(libraries, savedDisabledLibraryIDs)
        : savedDisabledLibraryIDs,
    );
  }, [savedDisabledLibraryIDs, libraries]);

  useEffect(() => {
    if (!libraries) return;
    // eslint-disable-next-line react-hooks/set-state-in-effect -- mirrors the saved order into editable state
    setOrderedLibraries(
      savedLibraryOrder.length > 0 ? applyLibraryOrder(libraries, savedLibraryOrder) : libraries,
    );
  }, [libraries, savedLibraryOrder]);

  function saveDisabledLibraries(nextDisabledLibraryIDs: number[], rollbackIDs: number[]) {
    setDisabledLibraryIDs(nextDisabledLibraryIDs);
    setSetting.mutate(
      {
        key: SETTING_KEYS.UI_DISABLED_LIBRARY_IDS,
        value: normalizeLibraryIDs(nextDisabledLibraryIDs),
        identity: PROFILE_SCOPE,
      },
      {
        onError: () => {
          setDisabledLibraryIDs(rollbackIDs);
          toast.error(t("web.settings.library.visibilitySaveFailed"));
        },
      },
    );
  }

  function handleLibraryToggle(libraryId: number, enabled: boolean) {
    if (!libraries) return;

    const current = disabledLibraryIDs;
    const next = enabled
      ? current.filter((id) => id !== libraryId)
      : sortLibrariesByOrder(libraries, [...current, libraryId]);

    saveDisabledLibraries(next, current);
  }

  function handleEnableAll() {
    saveDisabledLibraries([], disabledLibraryIDs);
  }

  function handleDisableAll() {
    if (!libraries) return;
    saveDisabledLibraries(
      libraries.map((library) => library.id),
      disabledLibraryIDs,
    );
  }

  function handleDragStart(event: DragStartEvent) {
    setActiveId(event.active.id as number);
  }

  function handleDragEnd(event: DragEndEvent) {
    setActiveId(null);
    const { active, over } = event;
    if (!over || active.id === over.id) return;
    const oldIndex = orderedLibraries.findIndex((l) => l.id === active.id);
    const newIndex = orderedLibraries.findIndex((l) => l.id === over.id);
    if (oldIndex === -1 || newIndex === -1) return;
    const next = arrayMove(orderedLibraries, oldIndex, newIndex);
    const prev = orderedLibraries;
    setOrderedLibraries(next);
    setSetting.mutate(
      {
        key: SETTING_KEYS.UI_LIBRARY_ORDER,
        value: normalizeLibraryIDs(next.map((l) => l.id)),
        identity: PROFILE_SCOPE,
      },
      {
        onError: () => {
          setOrderedLibraries(prev);
          toast.error(t("web.settings.library.orderSaveFailed"));
        },
      },
    );
  }

  function handleDragCancel() {
    setActiveId(null);
  }

  const activeLibrary = activeId != null ? orderedLibraries.find((l) => l.id === activeId) : null;
  const sortableAccessibility = useSortableAccessibility(
    (orderedLibraries.length > 0 ? orderedLibraries : (libraries ?? [])).map((library) => ({
      id: library.id,
      name: library.name,
    })),
  );

  if (librariesLoading || libraryPrefsLoading || profileLoading || playbackPrefsLoading) {
    return <div className="text-muted-foreground pt-4">{t("web.settings.library.loading")}</div>;
  }

  if (!libraries || libraries.length === 0) {
    return <div className="text-muted-foreground pt-4">{t("web.settings.library.empty")}</div>;
  }

  if (!currentProfile) {
    return <div className="text-muted-foreground pt-4">{t("web.settings.library.noProfile")}</div>;
  }

  const displayLibraries = orderedLibraries.length > 0 ? orderedLibraries : libraries;
  const visibleCount = libraries.filter(
    (library) => !disabledLibraryIDs.includes(library.id),
  ).length;
  const profileDefaults = {
    audioLanguage:
      (profileDefaultSettings?.[SETTING_KEYS.PLAYBACK_AUDIO_LANGUAGE]?.value as string | null) ??
      null,
    subtitleLanguage:
      (profileDefaultSettings?.[SETTING_KEYS.PLAYBACK_SUBTITLE_LANGUAGE]?.value as string | null) ??
      null,
    fallbackSubtitleLanguage:
      (profileDefaultSettings?.[SETTING_KEYS.PLAYBACK_SUBTITLE_FALLBACK_LANGUAGE]?.value as
        | string
        | null) ?? null,
    subtitleMode:
      (profileDefaultSettings?.[SETTING_KEYS.PLAYBACK_SUBTITLE_MODE]?.value as
        | string
        | undefined) ?? "auto",
    showForcedSubtitles:
      (profileDefaultSettings?.[SETTING_KEYS.PLAYBACK_SHOW_FORCED_SUBTITLES]?.value as
        | boolean
        | undefined) ?? true,
  };

  return (
    <div className="space-y-6">
      <PageHeader
        title={t("web.settings.library.title")}
        subtitle={t("web.settings.library.subtitle")}
      />

      <SettingsGroup
        title={t("web.settings.library.browsing.title")}
        description={t("web.settings.library.browsing.description")}
      >
        <RememberLibraryPageStateSetting />
      </SettingsGroup>

      <div className="surface-panel-subtle flex flex-col gap-4 rounded-[1.4rem] p-4 sm:flex-row sm:items-center sm:justify-between">
        <p className="text-muted-foreground text-sm leading-relaxed">
          {t("web.settings.library.visibleCount", {
            count: libraries.length,
            count_text: libraries.length,
            visible: visibleCount,
            strong: (chunks) => <span className="text-foreground font-medium">{chunks}</span>,
          })}
        </p>
        <div className="flex flex-col gap-2 sm:flex-row">
          <Button
            size="sm"
            variant="outline"
            className="gap-1.5 sm:min-w-[120px]"
            onClick={handleEnableAll}
            disabled={setSetting.isPending || visibleCount === libraries.length}
          >
            <Eye className="size-3.5" />
            {t("web.settings.library.showAll")}
          </Button>
          <Button
            size="sm"
            variant="outline"
            className="gap-1.5 sm:min-w-[120px]"
            onClick={handleDisableAll}
            disabled={setSetting.isPending || visibleCount === 0}
          >
            <EyeOff className="size-3.5" />
            {t("web.settings.library.hideAll")}
          </Button>
        </div>
      </div>

      <DndContext
        sensors={sensors}
        collisionDetection={closestCenter}
        accessibility={sortableAccessibility}
        onDragStart={handleDragStart}
        onDragEnd={handleDragEnd}
        onDragCancel={handleDragCancel}
      >
        <SortableContext
          items={displayLibraries.map((l) => l.id)}
          strategy={verticalListSortingStrategy}
        >
          <div className="space-y-3">
            {displayLibraries.map((library) => {
              const enabled = !disabledLibraryIDs.includes(library.id);
              return (
                <SortableLibraryCard key={`${currentProfile.id}:${library.id}`} id={library.id}>
                  <LibraryCard
                    library={library}
                    enabled={enabled}
                    visibilityDisabled={setSetting.isPending}
                    profileDefaults={profileDefaults}
                    onToggleVisibility={(checked) => handleLibraryToggle(library.id, checked)}
                  />
                </SortableLibraryCard>
              );
            })}
          </div>
        </SortableContext>
        <DragOverlay {...overlayMotion}>
          {activeLibrary ? (
            <div className="surface-panel flex items-center gap-3 rounded-[1.5rem] px-4 py-4 shadow-lg">
              <GripVertical className="text-muted-foreground h-4 w-4" />
              <span className="text-sm font-medium">{activeLibrary.name}</span>
              <Badge variant="outline" className="capitalize">
                {libraryTypeLabel(activeLibrary.type)}
              </Badge>
            </div>
          ) : null}
        </DragOverlay>
      </DndContext>
    </div>
  );
}
