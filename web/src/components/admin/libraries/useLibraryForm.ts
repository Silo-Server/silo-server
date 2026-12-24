import { useMemo, useState } from "react";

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
import { t as translate, useT, type MessageKey } from "@/i18n";
import { BOOK_FORMATS, holdsBookFormat, isBooksLibraryType } from "@/lib/bookFormats";
import { PROVIDER_TRAILER_KINDS } from "@/lib/extraKinds";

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

// mergeChainWithDefaults fills content levels the saved chain doesn't cover
// (e.g. a library created before a level existed) with the server-computed
// defaults, without touching levels the chain already defines.
function mergeChainWithDefaults(
  chain: Record<string, LevelChainItem[]>,
  defaults: Record<string, LevelChainItem[]>,
  libraryType: string,
): Record<string, LevelChainItem[]> {
  const merged = { ...chain };
  for (const level of contentLevelsForType(libraryType)) {
    if (!merged[level] || merged[level].length === 0) {
      merged[level] = defaults[level] ?? [];
    }
  }
  return merged;
}

function buildProviderChainBody(activeLevelChains: Record<string, LevelChainItem[]>) {
  return {
    levels: Object.fromEntries(
      Object.entries(activeLevelChains).map(([level, items]) => [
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

export function useLibraryForm({
  library,
  onClose,
  onSaved,
  resetAfterCreate = false,
}: UseLibraryFormOptions) {
  const t = useT();
  const [name, setName] = useState(library?.name ?? "");
  const [paths, setPaths] = useState<string[]>(library?.paths?.length ? library.paths : [""]);
  const [type, setType] = useState(library?.type ?? "movies");
  const settingSupport = librarySettingSupport(type);
  const isBooks = isBooksLibraryType(type);
  const [bookFormats, setBookFormats] = useState<readonly BookFormat[]>(
    library?.book_formats ?? BOOK_FORMATS,
  );
  const savedFormats = BOOK_FORMATS.filter((format) => library && holdsBookFormat(library, format));
  const hidesBookFormat = savedFormats.some((format) => !bookFormats.includes(format));
  const [refusedType, setRefusedType] = useState<string | null>(null);
  const [enabled, setEnabled] = useState(library?.enabled ?? true);
  const [metadataLanguage, setMetadataLanguage] = useState(library?.metadata_language ?? "en");
  const [autoTranslateMetadata, setAutoTranslateMetadata] = useState(
    library?.auto_translate_metadata ?? false,
  );
  const [chapterThumbnailsEnabled, setChapterThumbnailsEnabled] = useState(
    library?.chapter_thumbnails_enabled ?? false,
  );
  const savedTrickplay = library?.trickplay_enabled ?? false;
  const [trickplayEnabled, setTrickplayEnabled] = useState(savedTrickplay);
  const savedTrickplayGenerate = library?.trickplay_generate ?? true;
  const [trickplayGenerate, setTrickplayGenerate] = useState(savedTrickplayGenerate);
  const savedBoxSets = library?.box_sets_enabled ?? false;
  const savedBoxSetMinMovies = library?.box_set_min_movies ?? DEFAULT_BOX_SET_MIN_MOVIES;
  const savedBoxSetsInSearch = library?.box_sets_in_search ?? true;
  const [boxSetsEnabled, setBoxSetsEnabled] = useState(savedBoxSets);
  const [boxSetMinMovies, setBoxSetMinMovies] = useState(savedBoxSetMinMovies);
  const [boxSetsInSearch, setBoxSetsInSearch] = useState(savedBoxSetsInSearch);
  // A new library follows its type's default until the switch is set:
  // detection is on for series and mixed libraries and off for movies.
  const [introDetectionChoice, setIntroDetectionEnabled] = useState<boolean | null>(
    library ? (library.intro_detection_enabled ?? true) : null,
  );
  const introDetectionEnabled = introDetectionChoice ?? !settingSupport.creditsOnlyDetection;
  const [trailerKinds, setTrailerKinds] = useState<string[]>(
    library?.trailer_kinds ?? [...PROVIDER_TRAILER_KINDS],
  );
  const [realtimeMonitoring, setRealtimeMonitoring] = useState(
    library?.realtime_monitoring ?? true,
  );
  const savedEpisodeOrderProvider = library?.episode_order_provider ?? "";
  const [episodeOrderChoice, setEpisodeOrderProvider] = useState(savedEpisodeOrderProvider);
  const [levelChains, setLevelChains] = useState<Record<string, LevelChainItem[]>>({});
  const [chainDirty, setChainDirty] = useState(false);
  const [submitAttempted, setSubmitAttempted] = useState(false);

  const createMutation = useCreateLibrary();
  const updateMutation = useUpdateLibrary();
  const setChainMutation = useSetLibraryProviders();
  const { data: currentChain } = useLibraryProviders(
    library?.id ?? null,
    library && isBooksLibraryType(library.type) ? BOOK_FORMATS : undefined,
  );
  // The server computes default chains (same logic that seeds them on create),
  // so the form never re-derives defaults from plugin manifests client-side.
  const { data: providerDefaults, isLoading: defaultsLoading } = useLibraryProviderDefaults(type);

  const isPending =
    createMutation.isPending || updateMutation.isPending || setChainMutation.isPending;

  const defaultLevelChains = useMemo(
    () => levelChainsFromResponse(providerDefaults),
    [providerDefaults],
  );
  const resolvedLevelChains = useMemo(() => {
    if (!library) {
      return defaultLevelChains;
    }
    if (currentChain === undefined) {
      return levelChains;
    }
    return mergeChainWithDefaults(levelChainsFromResponse(currentChain), defaultLevelChains, type);
  }, [currentChain, defaultLevelChains, levelChains, library, type]);
  const allLevelChains = chainDirty ? levelChains : resolvedLevelChains;
  const contentLevels = isBooks ? bookFormats : contentLevelsForType(type);
  // The server keeps the chain of a format that is off, so its level is neither shown nor sent.
  const activeLevelChains = isBooks
    ? Object.fromEntries(bookFormats.map((format) => [format, allLevelChains[format] ?? []]))
    : allLevelChains;
  // The chain editor has nothing truthful to show until the server chain (for
  // an existing library) and the type's defaults have arrived; local edits
  // always render immediately.
  const chainLoading =
    !chainDirty && (defaultsLoading || (library !== null && currentChain === undefined));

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
    setPaths(next);
  }

  function addPath() {
    setPaths([...paths, ""]);
  }

  function removePath(index: number) {
    setPaths(paths.filter((_, i) => i !== index));
  }

  function mergeBrowsedPaths(selectedPaths: string[]) {
    const merged = [...paths.filter((path) => path.trim())];
    for (const selectedPath of selectedPaths) {
      if (!merged.includes(selectedPath)) {
        merged.push(selectedPath);
      }
    }
    setPaths(merged.length > 0 ? merged : [""]);
  }

  function handleTypeChange(newType: string) {
    setType(newType);
    if (!library) {
      // Drop any local chain edits: the new type's defaults come from the
      // server, and with a clean chain the create flow lets the server-seeded
      // chain stand instead of writing one back.
      setLevelChains({});
      setChainDirty(false);
    }
  }

  function toggleTrailerKind(kind: string) {
    setTrailerKinds((current) =>
      current.includes(kind) ? current.filter((k) => k !== kind) : [...current, kind],
    );
  }

  // reorderLevel and toggleLevelProvider act on a level's remote providers;
  // the local metadata entry stays first and follows its own switch.
  function reorderLevel(level: string, remote: LevelChainItem[]) {
    const items = activeLevelChains[level] ?? [];
    setLevelChains({ ...allLevelChains, [level]: withLocalFirst(items, remote) });
    setChainDirty(true);
  }

  function toggleLevelProvider(level: string, remoteIndex: number) {
    const items = activeLevelChains[level] ?? [];
    const remote = items.filter((item) => !item.local);
    remote[remoteIndex] = { ...remote[remoteIndex]!, enabled: !remote[remoteIndex]!.enabled };
    setLevelChains({ ...allLevelChains, [level]: withLocalFirst(items, remote) });
    setChainDirty(true);
  }

  const remoteChains = remoteLevelChains(activeLevelChains);
  const localMetadataEntries = Object.values(activeLevelChains)
    .flat()
    .filter((item) => item.local);

  function toggleLocalMetadata(enabled: boolean) {
    setLevelChains(setLocalMetadataEnabled(allLevelChains, enabled));
    setChainDirty(true);
  }

  function finishCreate(created: Library) {
    onSaved?.(created);
    if (resetAfterCreate) {
      setName("");
      setPaths([""]);
      setSubmitAttempted(false);
    } else {
      onClose?.();
    }
  }

  function submit(): { ok: boolean; errors: LibraryFormErrors } {
    setSubmitAttempted(true);
    setRefusedType(null);
    if (allErrors.name || allErrors.paths) {
      return { ok: false, errors: allErrors };
    }

    const body: CreateLibraryRequest = {
      name: name.trim(),
      paths: paths.filter((p) => p.trim()),
      type,
      enabled,
      metadata_language: metadataLanguage,
      auto_translate_metadata: autoTranslateMetadata,
      chapter_thumbnails_enabled: settingSupport.chapterThumbnails && chapterThumbnailsEnabled,
      intro_detection_enabled: settingSupport.introDetection && introDetectionEnabled,
      trailer_kinds: settingSupport.trailers ? trailerKinds : [],
      realtime_monitoring: realtimeMonitoring,
    };
    // Sent only when they change: a list read before another admin's change
    // would hide or show books again.
    const addsBookFormat = bookFormats.some((format) => !savedFormats.includes(format));
    if (isBooks && (hidesBookFormat || addsBookFormat)) {
      body.book_formats = [...bookFormats];
    }
    // Sent only when it changes: servers without seek previews reject the
    // member, and a web build can reach one during a rolling upgrade.
    const trickplay = settingSupport.trickplay && trickplayEnabled;
    if (trickplay !== savedTrickplay) {
      body.trickplay_enabled = trickplay;
    }
    // Saved even while previews are off, so turning them back on keeps the
    // choice. Only a server with sidecar support shows the switch.
    if (trickplayGenerate !== savedTrickplayGenerate) {
      body.trickplay_generate = trickplayGenerate;
    }
    // Sent only when they change, for the same reason.
    const boxSets = settingSupport.boxSets && boxSetsEnabled;
    if (boxSets !== savedBoxSets) {
      body.box_sets_enabled = boxSets;
    }
    if (boxSets && boxSetMinMovies !== savedBoxSetMinMovies) {
      body.box_set_min_movies = boxSetMinMovies;
    }
    if (boxSets && boxSetsInSearch !== savedBoxSetsInSearch) {
      body.box_sets_in_search = boxSetsInSearch;
    }

    // Update only, and only when it changes: a change renumbers the library.
    if (
      library &&
      settingSupport.episodeOrder &&
      episodeOrderChoice !== savedEpisodeOrderProvider
    ) {
      body.episode_order_provider = episodeOrderChoice;
    }

    if (library) {
      updateMutation.mutate(
        { id: library.id, body },
        {
          onSuccess: () => {
            if (chainDirty) {
              setChainMutation.mutate(
                {
                  id: library.id,
                  body: buildProviderChainBody(activeLevelChains),
                },
                { onSuccess: () => onClose?.() },
              );
            } else {
              onClose?.();
            }
          },
          onError: (error) => {
            if (isLibraryTypeRefusal(error)) setRefusedType(type);
          },
        },
      );
      return { ok: true, errors: {} };
    }

    if (chainDirty) {
      body.providers = buildProviderChainBody(activeLevelChains);
    }
    createMutation.mutate(body, { onSuccess: finishCreate });
    return { ok: true, errors: {} };
  }

  return {
    library,
    settingSupport,
    name,
    setName,
    paths,
    updatePath,
    addPath,
    removePath,
    mergeBrowsedPaths,
    type,
    handleTypeChange,
    // The change needs an empty library, which only the server can tell.
    crossesBooksType: !!library && isBooks !== isBooksLibraryType(library.type),
    isBooks,
    bookFormats,
    setBookFormats,
    hidesBookFormat,
    enabled,
    setEnabled,
    metadataLanguage,
    setMetadataLanguage,
    autoTranslateMetadata,
    setAutoTranslateMetadata,
    chapterThumbnailsEnabled,
    setChapterThumbnailsEnabled,
    trickplayEnabled,
    setTrickplayEnabled,
    trickplayGenerate,
    setTrickplayGenerate,
    boxSetsEnabled,
    setBoxSetsEnabled,
    boxSetMinMovies,
    setBoxSetMinMovies,
    boxSetsInSearch,
    setBoxSetsInSearch,
    introDetectionEnabled,
    setIntroDetectionEnabled,
    trailerKinds,
    toggleTrailerKind,
    realtimeMonitoring,
    setRealtimeMonitoring,
    // The order shows follow: the saved choice, else the first remote
    // provider the episode chain runs (what the server falls back to).
    episodeOrderProvider:
      episodeOrderChoice || episodeChainProvider(remoteChains["episode"] ?? []) || "tvdb",
    episodeOrderChanged: !!library && episodeOrderChoice !== savedEpisodeOrderProvider,
    setEpisodeOrderProvider,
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
