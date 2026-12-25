import { useEffect, useMemo, useRef, useState } from "react";

import type {
  BookFormat,
  CreateLibraryRequest,
  Library,
  LibraryProviderChainResponse,
} from "@/api/types";
import { isLibraryTypeRefusal } from "@/api/v2/libraries";
import {
  useCreateLibrary,
  useLibraryProviderDefaults,
  useLibraryProviders,
  useSetLibraryProviders,
  useUpdateLibrary,
} from "@/hooks/queries/admin/libraries";
import { isDefinitiveSettingMutationRejection } from "@/hooks/queries/settingValues";
import { t as translate, useT, type MessageKey } from "@/i18n";
import { BOOK_FORMATS, holdsBookFormat, isBooksLibraryType } from "@/lib/bookFormats";
import { PROVIDER_TRAILER_KINDS } from "@/lib/extraKinds";
import { sameProviderChain } from "@/lib/providerChains";

import { DEFAULT_BOX_SET_MIN_MOVIES, librarySettingSupport } from "./libraryTypes";

export type LevelChainItem = {
  plugin_installation_id: number;
  capability_id: string;
  provider_slug: string;
  enabled: boolean;
  /** The built-in local metadata provider: pinned first, switched on or off for every level at once. */
  local?: boolean;
};

// hasChainProviders reports whether the server's resolved provider chains (a
// library's saved chain merged with the server-computed defaults) expose any
// provider — used only to decide between the chain editor and the "install a
// plugin" empty state. Built-in host providers (NFO) appear in the server
// response without any plugin installation, so this gate must not depend on
// installed plugins.
function hasChainProviders(chains: Record<string, LevelChainItem[]>): boolean {
  return Object.values(chains).some((items) => items.length > 0);
}

export interface LibraryFormErrors {
  name?: string;
  paths?: string;
  /** The server refused the type: only an empty library changes to or from books. */
  type?: string;
}

export interface UseLibraryFormOptions {
  library: Library | null;
  onClose?: () => void;
  onSaved?: (library: Library) => void;
  resetAfterCreate?: boolean;
}

function contentLevelsForType(libraryType: string): readonly string[] {
  switch (libraryType) {
    case "series":
      return ["series", "season", "episode"];
    case "movies":
      return ["movie"];
    case "mixed":
      return ["movie", "series", "season", "episode", "audiobook", "ebook"];
    case "books":
      // A format's name is also the content level of its items.
      return BOOK_FORMATS;
    case "manga":
      return ["manga"];
    case "podcasts":
      return ["podcast", "podcast_episode"];
    default:
      return [];
  }
}

const CONTENT_LEVEL_LABELS: Readonly<Record<string, MessageKey>> = {
  movie: "web.admin.common.libraryEditor.contentLevel.movie",
  series: "web.admin.common.libraryEditor.contentLevel.series",
  season: "web.admin.common.libraryEditor.contentLevel.season",
  episode: "web.admin.common.libraryEditor.contentLevel.episode",
  audiobook: "web.admin.common.libraryEditor.contentLevel.audiobook",
  ebook: "web.admin.common.libraryEditor.contentLevel.ebook",
  manga: "web.admin.common.libraryEditor.contentLevel.manga",
  podcast: "web.admin.common.libraryEditor.contentLevel.podcast",
  podcast_episode: "web.admin.common.libraryEditor.contentLevel.podcastEpisode",
};

/** A content level's name; a level this build does not know is spelled from its id. */
export function contentLevelLabel(level: string): string {
  const key = CONTENT_LEVEL_LABELS[level];
  if (key) return translate(key);
  return level
    .split("_")
    .map((part) => part.charAt(0).toUpperCase() + part.slice(1))
    .join(" ");
}

// levelChainsFromResponse converts a provider-chain API response (a library's
// saved chain, or the server-computed defaults for a library type) into the
// editor's per-level item lists, preserving server priority order with the
// local metadata entry first, where the server always runs it.
function levelChainsFromResponse(
  response: LibraryProviderChainResponse | null | undefined,
): Record<string, LevelChainItem[]> {
  const mapped: Record<string, LevelChainItem[]> = {};
  for (const [level, entries] of Object.entries(response?.levels ?? {})) {
    mapped[level] = [...entries]
      .sort((a, b) => {
        if (Boolean(a.local) !== Boolean(b.local)) return a.local ? -1 : 1;
        return a.priority - b.priority;
      })
      .map((entry) => ({
        plugin_installation_id: entry.plugin_installation_id,
        capability_id: entry.capability_id,
        provider_slug: entry.provider_slug,
        enabled: entry.enabled,
        local: Boolean(entry.local),
      }));
  }
  return mapped;
}

// remoteLevelChains drops the local metadata entries, which the editor shows
// as one pinned switch instead of a row per level.
export function remoteLevelChains(
  chains: Record<string, LevelChainItem[]>,
): Record<string, LevelChainItem[]> {
  return Object.fromEntries(
    Object.entries(chains).map(([level, items]) => [level, items.filter((item) => !item.local)]),
  );
}

// setLocalMetadataEnabled turns the local metadata entry on or off at every
// level that has one.
export function setLocalMetadataEnabled(
  chains: Record<string, LevelChainItem[]>,
  enabled: boolean,
): Record<string, LevelChainItem[]> {
  return Object.fromEntries(
    Object.entries(chains).map(([level, items]) => [
      level,
      items.map((item) => (item.local ? { ...item, enabled } : item)),
    ]),
  );
}

// withLocalFirst rebuilds one level from its local entries and the given
// remote ones, so edits to the remote order can never move local metadata.
function withLocalFirst(items: LevelChainItem[], remote: LevelChainItem[]): LevelChainItem[] {
  return [...items.filter((item) => item.local), ...remote];
}

function buildProviderChainBody(levelChains: Record<string, LevelChainItem[]>) {
  return {
    levels: Object.fromEntries(
      Object.entries(levelChains).map(([level, items]) => [
        level,
        items.map((item, i) => ({
          plugin_installation_id: item.plugin_installation_id,
          capability_id: item.capability_id,
          priority: i,
          enabled: item.enabled,
        })),
      ]),
    ),
  };
}

/** The settings the form edits, under the names the API has for them. */
interface LibraryValues {
  name: string;
  paths: string[];
  type: string;
  /** Empty on a library that is not a books library. */
  book_formats: BookFormat[];
  enabled: boolean;
  metadata_language: string;
  auto_translate_metadata: boolean;
  chapter_thumbnails_enabled: boolean;
  trickplay_enabled: boolean;
  trickplay_generate: boolean;
  /** Whether Watch Companion may send the library's dialogue to the AI provider. */
  dialogue_processing_enabled: boolean;
  box_sets_enabled: boolean;
  box_set_min_movies: number;
  box_sets_in_search: boolean;
  /** Null on a new library until the switch is set: it follows the type's default. */
  intro_detection_enabled: boolean | null;
  trailer_kinds: string[];
  realtime_monitoring: boolean;
  episode_order_provider: string;
}

/** A library's settings, or those a new library starts with. */
function valuesOf(library: Library | null): LibraryValues {
  return {
    name: library?.name ?? "",
    paths: library?.paths?.length ? library.paths : [""],
    type: library?.type ?? "movies",
    book_formats: BOOK_FORMATS.filter((format) => library && holdsBookFormat(library, format)),
    enabled: library?.enabled ?? true,
    metadata_language: library?.metadata_language ?? "en",
    auto_translate_metadata: library?.auto_translate_metadata ?? false,
    chapter_thumbnails_enabled: library?.chapter_thumbnails_enabled ?? false,
    trickplay_enabled: library?.trickplay_enabled ?? false,
    trickplay_generate: library?.trickplay_generate ?? true,
    dialogue_processing_enabled: library?.dialogue_processing_enabled ?? false,
    box_sets_enabled: library?.box_sets_enabled ?? false,
    box_set_min_movies: library?.box_set_min_movies ?? DEFAULT_BOX_SET_MIN_MOVIES,
    box_sets_in_search: library?.box_sets_in_search ?? true,
    intro_detection_enabled: library ? (library.intro_detection_enabled ?? true) : null,
    trailer_kinds: library?.trailer_kinds ?? [...PROVIDER_TRAILER_KINDS],
    realtime_monitoring: library?.realtime_monitoring ?? true,
    episode_order_provider: library?.episode_order_provider ?? "",
  };
}

const sameValue = (a: unknown, b: unknown) => JSON.stringify(a) === JSON.stringify(b);

export function useLibraryForm({
  library,
  onClose,
  onSaved,
  resetAfterCreate = false,
}: UseLibraryFormOptions) {
  const t = useT();
  // What the server is known to have, and what the admin changed in the form. A save sends only
  // the changes: somebody else may have changed the rest.
  const [saved, setSaved] = useState(library);
  const savedValues = useMemo(() => valuesOf(saved), [saved]);
  const [edits, setEdits] = useState<Partial<LibraryValues>>({});
  const values = { ...savedValues, ...edits };
  const edit = (change: Partial<LibraryValues>) => setEdits((now) => ({ ...now, ...change }));

  const { name, paths, type } = values;
  const settingSupport = librarySettingSupport(type);
  const isBooks = isBooksLibraryType(type);
  const typeChanged = type !== savedValues.type;
  const bookFormats = values.book_formats.length > 0 ? values.book_formats : BOOK_FORMATS;
  const hidesBookFormat = savedValues.book_formats.some((format) => !bookFormats.includes(format));
  const introDetectionEnabled =
    values.intro_detection_enabled ?? !settingSupport.creditsOnlyDetection;
  const [refusedType, setRefusedType] = useState<string | null>(null);
  // By library type, then content level: a level means something else in each type's defaults.
  const [chainEdits, setChainEdits] = useState<
    Record<string, Record<string, LevelChainItem[]> | undefined>
  >({});
  const [submitAttempted, setSubmitAttempted] = useState(false);
  // What was sent since `saved` without an answer: the server can have either. The next save sends
  // the form's choice for all of it, also where that is what `saved` has.
  const unanswered = useRef<Array<Partial<LibraryValues>>>([]);
  const unansweredLevels = useRef(new Set<string>());
  const saving = useRef(false);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const createMutation = useCreateLibrary();
  const updateMutation = useUpdateLibrary();
  const setChainMutation = useSetLibraryProviders();
  const { data: currentChain } = useLibraryProviders(
    saved?.id ?? null,
    saved && isBooksLibraryType(saved.type) ? BOOK_FORMATS : undefined,
  );
  // The server computes default chains (same logic that seeds them on create),
  // so the form never re-derives defaults from plugin manifests client-side.
  const {
    data: providerDefaults,
    isLoading: defaultsLoading,
    refetch: loadDefaults,
  } = useLibraryProviderDefaults(type);

  const isPending =
    createMutation.isPending || updateMutation.isPending || setChainMutation.isPending;

  const defaultChains = useMemo(
    () => levelChainsFromResponse(providerDefaults),
    [providerDefaults],
  );
  const savedChains = useMemo(() => levelChainsFromResponse(currentChain), [currentChain]);
  const editedChains = chainEdits[type] ?? {};
  // A level the library has no chain for yet (its type is new, or the level is) shows the default.
  const chainOf = (level: string): LevelChainItem[] =>
    editedChains[level] ??
    (savedChains[level]?.length ? savedChains[level] : (defaultChains[level] ?? []));
  const chainsOf = (levels: readonly string[]) =>
    Object.fromEntries(levels.map((level) => [level, chainOf(level)]));
  const editChains = (chains: Record<string, LevelChainItem[]>) =>
    setChainEdits((now) => ({ ...now, [type]: { ...now[type], ...chains } }));
  // The server keeps the chain of a format that is off, so its level is neither shown nor sent.
  const contentLevels = isBooks ? bookFormats : contentLevelsForType(type);
  const activeLevelChains = chainsOf(contentLevels);
  // The chain editor has nothing truthful to show until the server chain (for
  // an existing library) and the type's defaults have arrived.
  const chainLoading = defaultsLoading || (saved !== null && currentChain === undefined);

  const allErrors = useMemo<LibraryFormErrors>(() => {
    const next: LibraryFormErrors = {};
    if (!name.trim()) next.name = t("web.admin.common.libraryEditor.errors.nameRequired");
    if (!paths.some((p) => p.trim()))
      next.paths = t("web.admin.common.libraryEditor.errors.pathsRequired");
    return next;
  }, [name, paths, t]);
  const errors: LibraryFormErrors = submitAttempted ? { ...allErrors } : {};
  if (refusedType === type) {
    errors.type = t("web.admin.common.libraryEditor.errors.booksTypeNotEmpty");
  }

  function updatePath(index: number, value: string) {
    const next = [...paths];
    next[index] = value;
    edit({ paths: next });
  }

  function addPath() {
    edit({ paths: [...paths, ""] });
  }

  function removePath(index: number) {
    edit({ paths: paths.filter((_, i) => i !== index) });
  }

  function mergeBrowsedPaths(selectedPaths: string[]) {
    const merged = [...paths.filter((path) => path.trim())];
    for (const selectedPath of selectedPaths) {
      if (!merged.includes(selectedPath)) {
        merged.push(selectedPath);
      }
    }
    edit({ paths: merged.length > 0 ? merged : [""] });
  }

  function toggleTrailerKind(kind: string) {
    setEdits((now) => {
      const kinds = now.trailer_kinds ?? savedValues.trailer_kinds;
      return {
        ...now,
        trailer_kinds: kinds.includes(kind) ? kinds.filter((k) => k !== kind) : [...kinds, kind],
      };
    });
  }

  // reorderLevel and toggleLevelProvider act on a level's remote providers;
  // the local metadata entry stays first and follows its own switch.
  function reorderLevel(level: string, remote: LevelChainItem[]) {
    editChains({ [level]: withLocalFirst(chainOf(level), remote) });
  }

  function toggleLevelProvider(level: string, remoteIndex: number) {
    const remote = chainOf(level).filter((item) => !item.local);
    remote[remoteIndex] = { ...remote[remoteIndex]!, enabled: !remote[remoteIndex]!.enabled };
    reorderLevel(level, remote);
  }

  const remoteChains = remoteLevelChains(activeLevelChains);
  const localMetadataEntries = Object.values(activeLevelChains)
    .flat()
    .filter((item) => item.local);

  function toggleLocalMetadata(enabled: boolean) {
    // With a format that is off, so that it has the same choice when it is switched on.
    const levels = isBooks ? BOOK_FORMATS : contentLevels;
    editChains(setLocalMetadataEnabled(chainsOf(levels), enabled));
  }

  function finishCreate(created: Library) {
    onSaved?.(created);
    if (resetAfterCreate) {
      edit({ name: "", paths: [""] });
      setSubmitAttempted(false);
    } else {
      onClose?.();
    }
  }

  /** Every setting as this type of library would save it. */
  function settingsToSave() {
    const boxSets = settingSupport.boxSets && values.box_sets_enabled;
    return {
      name: name.trim(),
      paths: paths.filter((p) => p.trim()),
      type,
      ...(isBooks ? { book_formats: [...bookFormats] } : {}),
      enabled: values.enabled,
      metadata_language: values.metadata_language,
      auto_translate_metadata: values.auto_translate_metadata,
      chapter_thumbnails_enabled:
        settingSupport.chapterThumbnails && values.chapter_thumbnails_enabled,
      trickplay_enabled: settingSupport.trickplay && values.trickplay_enabled,
      // Saved even while previews are off, so turning them back on keeps the choice.
      trickplay_generate: values.trickplay_generate,
      dialogue_processing_enabled: settingSupport.dialogue && values.dialogue_processing_enabled,
      box_sets_enabled: boxSets,
      ...(boxSets
        ? {
            box_set_min_movies: values.box_set_min_movies,
            box_sets_in_search: values.box_sets_in_search,
          }
        : {}),
      intro_detection_enabled: settingSupport.introDetection && introDetectionEnabled,
      trailer_kinds: settingSupport.trailers ? values.trailer_kinds : [],
      realtime_monitoring: values.realtime_monitoring,
      ...(settingSupport.episodeOrder
        ? { episode_order_provider: values.episode_order_provider }
        : {}),
    };
  }

  /** The settings that the admin changed, that the new type turns off, or that lost their answer. */
  function changedSettings(): Partial<ReturnType<typeof settingsToSave>> {
    return Object.fromEntries(
      Object.entries(settingsToSave()).filter(
        ([key, value]) =>
          unanswered.current.some((sent) => key in sent) ||
          ((typeChanged || key in edits) &&
            !sameValue(value, savedValues[key as keyof LibraryValues])),
      ),
    );
  }

  /**
   * The provider chains to save. A new type's levels have none yet, so they get the defaults the
   * form shows; from then on they count as edits, so that a second try sends them again.
   */
  async function changedChains(): Promise<Record<string, LevelChainItem[]>> {
    const chains: Record<string, LevelChainItem[]> = { ...editedChains };
    if (typeChanged) {
      const defaults = levelChainsFromResponse(
        // Saved before they were there.
        providerDefaults ?? (await loadDefaults({ cancelRefetch: false })).data,
      );
      for (const level of contentLevels) {
        if (!savedChains[level]?.length && defaults[level]?.length) {
          chains[level] ??= defaults[level];
        }
      }
      editChains(chains);
    }
    return Object.fromEntries(
      Object.entries(chains).filter(
        ([level, chain]) =>
          contentLevels.includes(level) &&
          (unansweredLevels.current.has(level) ||
            !sameProviderChain(chain, savedChains[level] ?? [])),
      ),
    );
  }

  /** Both steps go on when the dialog closes: the providers belong to the settings before them. */
  async function saveChanges(id: number) {
    const body = changedSettings();
    const chains = await changedChains();
    if (Object.keys(body).length > 0) {
      const lists = [savedValues, ...unanswered.current].flatMap(({ paths }) =>
        paths ? [paths] : [],
      );
      const updated = await updateMutation
        .mutateAsync({ id, body, pathsBefore: lists })
        .catch((error: unknown) => {
          if (!isDefinitiveSettingMutationRejection(error)) unanswered.current.push(body);
          throw error;
        });
      unanswered.current = [];
      setSaved(updated);
      // What was sent is what is saved now, or was joined there with somebody else's change.
      setEdits((now) =>
        Object.fromEntries(
          Object.entries(now).filter(([key, value]) => value !== edits[key as keyof LibraryValues]),
        ),
      );
    }
    if (Object.keys(chains).length > 0) {
      await setChainMutation
        .mutateAsync({ id, body: buildProviderChainBody(chains) })
        .catch((error: unknown) => {
          for (const level of Object.keys(chains)) unansweredLevels.current.add(level);
          throw error;
        });
      unansweredLevels.current.clear();
    }
  }

  function submit(): { ok: boolean; errors: LibraryFormErrors } {
    setSubmitAttempted(true);
    setRefusedType(null);
    if (allErrors.name || allErrors.paths) {
      return { ok: false, errors: allErrors };
    }
    if (saving.current) return { ok: true, errors: {} };

    if (saved) {
      saving.current = true;
      saveChanges(saved.id)
        .then(
          () => {
            if (mounted.current) onClose?.();
          },
          // The save hooks say what went wrong; the form shows this one beside the type.
          (error: unknown) => {
            if (isLibraryTypeRefusal(error)) setRefusedType(type);
          },
        )
        .finally(() => {
          saving.current = false;
        });
      return { ok: true, errors: {} };
    }

    const settings = settingsToSave();
    const body: CreateLibraryRequest = {
      ...settings,
      // Servers without these settings reject the members, and a
      // web build can reach one during a rolling upgrade.
      trickplay_enabled: settings.trickplay_enabled || undefined,
      trickplay_generate: settings.trickplay_generate ? undefined : false,
      dialogue_processing_enabled: settings.dialogue_processing_enabled || undefined,
      box_sets_enabled: settings.box_sets_enabled || undefined,
    };
    if (contentLevels.some((level) => editedChains[level])) {
      body.providers = buildProviderChainBody(activeLevelChains);
    }
    createMutation.mutate(body, { onSuccess: finishCreate });
    return { ok: true, errors: {} };
  }

  return {
    library,
    settingSupport,
    name,
    setName: (next: string) => edit({ name: next }),
    paths,
    updatePath,
    addPath,
    removePath,
    mergeBrowsedPaths,
    type,
    handleTypeChange: (next: string) => edit({ type: next }),
    // The change needs an empty library, which only the server can tell.
    crossesBooksType: !!saved && isBooks !== isBooksLibraryType(saved.type),
    isBooks,
    bookFormats,
    setBookFormats: (next: readonly BookFormat[]) => edit({ book_formats: [...next] }),
    hidesBookFormat: isBooks && hidesBookFormat,
    enabled: values.enabled,
    setEnabled: (next: boolean) => edit({ enabled: next }),
    metadataLanguage: values.metadata_language,
    setMetadataLanguage: (next: string) => edit({ metadata_language: next }),
    autoTranslateMetadata: values.auto_translate_metadata,
    setAutoTranslateMetadata: (next: boolean) => edit({ auto_translate_metadata: next }),
    chapterThumbnailsEnabled: values.chapter_thumbnails_enabled,
    setChapterThumbnailsEnabled: (next: boolean) => edit({ chapter_thumbnails_enabled: next }),
    trickplayEnabled: values.trickplay_enabled,
    setTrickplayEnabled: (next: boolean) => edit({ trickplay_enabled: next }),
    trickplayGenerate: values.trickplay_generate,
    setTrickplayGenerate: (next: boolean) => edit({ trickplay_generate: next }),
    dialogueEnabled: values.dialogue_processing_enabled,
    setDialogueEnabled: (next: boolean) => edit({ dialogue_processing_enabled: next }),
    boxSetsEnabled: values.box_sets_enabled,
    setBoxSetsEnabled: (next: boolean) => edit({ box_sets_enabled: next }),
    boxSetMinMovies: values.box_set_min_movies,
    setBoxSetMinMovies: (next: number) => edit({ box_set_min_movies: next }),
    boxSetsInSearch: values.box_sets_in_search,
    setBoxSetsInSearch: (next: boolean) => edit({ box_sets_in_search: next }),
    introDetectionEnabled,
    setIntroDetectionEnabled: (next: boolean) => edit({ intro_detection_enabled: next }),
    trailerKinds: values.trailer_kinds,
    toggleTrailerKind,
    realtimeMonitoring: values.realtime_monitoring,
    setRealtimeMonitoring: (next: boolean) => edit({ realtime_monitoring: next }),
    // The order shows follow: the saved choice, else the first remote
    // provider the episode chain runs (what the server falls back to).
    episodeOrderProvider:
      values.episode_order_provider ||
      episodeChainProvider(chainOf("episode").filter((item) => !item.local)) ||
      "tvdb",
    episodeOrderChanged:
      !!saved && values.episode_order_provider !== savedValues.episode_order_provider,
    setEpisodeOrderProvider: (next: string) => edit({ episode_order_provider: next }),
    contentLevels,
    activeLevelChains,
    remoteLevelChains: remoteChains,
    chainLoading,
    reorderLevel,
    toggleLevelProvider,
    hasLocalMetadata: localMetadataEntries.length > 0,
    // On when any level reads local files; the switch sets every level.
    localMetadataEnabled: localMetadataEntries.some((item) => item.enabled),
    toggleLocalMetadata,
    hasMetadataProviders: hasChainProviders(activeLevelChains),
    hasRemoteProviders: hasChainProviders(remoteChains),
    errors,
    isPending,
    submit,
  };
}

export type LibraryFormController = ReturnType<typeof useLibraryForm>;

/**
 * The episode order provider a chain follows when the library sets none: its
 * first enabled TVDB or TMDB entry, as the server resolves it.
 */
function episodeChainProvider(chain: LevelChainItem[]): "tvdb" | "tmdb" | "" {
  for (const item of chain) {
    if (!item.enabled) continue;
    const slug = item.provider_slug.toLowerCase();
    if (slug === "tvdb" || slug === "tmdb") return slug;
  }
  return "";
}
