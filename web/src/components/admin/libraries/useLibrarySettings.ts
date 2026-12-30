import { useMemo } from "react";

import type { CreateLibraryRequest, Library, LibraryProviderChainResponse } from "@/api/types";
import { useLibraryProviderDefaults, useLibraryProviders } from "@/hooks/queries/admin/libraries";
import { t as translate, type MessageKey } from "@/i18n";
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

function contentLevelsForType(libraryType: string): string[] {
  switch (libraryType) {
    case "series":
      return ["series", "season", "episode"];
    case "movies":
      return ["movie"];
    case "mixed":
      return ["movie", "series", "season", "episode", "audiobook", "ebook"];
    case "audiobooks":
      return ["audiobook"];
    case "ebooks":
    case "ebook":
      return ["ebook"];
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

/** What a new library gets for the settings settingsBody leaves out. */
export const NEW_LIBRARY_DEFAULTS = {
  trickplay_enabled: false,
  trickplay_generate: true,
  dialogue_processing_enabled: false,
  box_sets_enabled: false,
  box_set_min_movies: DEFAULT_BOX_SET_MIN_MOVIES,
  box_sets_in_search: true,
} satisfies Partial<CreateLibraryRequest>;

/** What someone changed in a library's settings; a missing member is as saved, or the default. */
export interface LibrarySettingsEdit {
  metadataLanguage?: string;
  autoTranslateMetadata?: boolean;
  chapterThumbnailsEnabled?: boolean;
  trickplayEnabled?: boolean;
  trickplayGenerate?: boolean;
  dialogueEnabled?: boolean;
  boxSetsEnabled?: boolean;
  boxSetMinMovies?: number;
  boxSetsInSearch?: boolean;
  introDetectionEnabled?: boolean;
  trailerKinds?: string[];
  realtimeMonitoring?: boolean;
  episodeOrderProvider?: string;
  /** Only the levels that were changed. */
  levelChains?: Record<string, LevelChainItem[]>;
  /** Whether every level reads local metadata. */
  localMetadata?: boolean;
}

/**
 * A library's settings for the editors, admin and setup: the values in effect,
 * their setters, and what to send. The caller holds the edit.
 */
export function useLibrarySettings({
  library,
  type,
  enabled = library?.enabled ?? true,
  edit,
  onEdit,
}: {
  library: Library | null;
  type: string;
  /** Whether the library will be on after saving; without it, as saved. */
  enabled?: boolean;
  edit: LibrarySettingsEdit;
  onEdit: (edit: LibrarySettingsEdit) => void;
}) {
  const settingSupport = librarySettingSupport(type);
  const set =
    <K extends keyof LibrarySettingsEdit>(key: K) =>
    (value: LibrarySettingsEdit[K]) =>
      onEdit({ ...edit, [key]: value });

  const savedMetadataLanguage = library?.metadata_language ?? "en";
  const metadataLanguage = edit.metadataLanguage ?? savedMetadataLanguage;
  const autoTranslateMetadata =
    edit.autoTranslateMetadata ?? library?.auto_translate_metadata ?? false;
  const chapterThumbnailsEnabled =
    edit.chapterThumbnailsEnabled ?? library?.chapter_thumbnails_enabled ?? false;
  const savedTrickplay = library?.trickplay_enabled ?? false;
  const trickplayEnabled = edit.trickplayEnabled ?? savedTrickplay;
  const savedTrickplayGenerate = library?.trickplay_generate ?? true;
  const trickplayGenerate = edit.trickplayGenerate ?? savedTrickplayGenerate;
  const savedDialogue = library?.dialogue_processing_enabled ?? false;
  const dialogueEnabled = edit.dialogueEnabled ?? savedDialogue;
  const savedBoxSets = library?.box_sets_enabled ?? false;
  const boxSetsEnabled = edit.boxSetsEnabled ?? savedBoxSets;
  const savedBoxSetMinMovies = library?.box_set_min_movies ?? DEFAULT_BOX_SET_MIN_MOVIES;
  const boxSetMinMovies = edit.boxSetMinMovies ?? savedBoxSetMinMovies;
  const savedBoxSetsInSearch = library?.box_sets_in_search ?? true;
  const boxSetsInSearch = edit.boxSetsInSearch ?? savedBoxSetsInSearch;
  // A new library follows its type's default until the switch is set:
  // detection is on for series and mixed libraries and off for movies.
  const introDetectionEnabled =
    edit.introDetectionEnabled ??
    (library ? (library.intro_detection_enabled ?? true) : !settingSupport.creditsOnlyDetection);
  const trailerKinds = edit.trailerKinds ?? library?.trailer_kinds ?? [...PROVIDER_TRAILER_KINDS];
  const realtimeMonitoring = edit.realtimeMonitoring ?? library?.realtime_monitoring ?? true;
  const savedEpisodeOrderProvider = library?.episode_order_provider ?? "";
  const episodeOrderChoice = edit.episodeOrderProvider ?? savedEpisodeOrderProvider;

  const { data: currentChain } = useLibraryProviders(library?.id ?? null);
  // The server computes default chains (same logic that seeds them on create),
  // so the editors never re-derive defaults from plugin manifests.
  const { data: providerDefaults, isLoading: defaultsLoading } = useLibraryProviderDefaults(type);
  const defaultLevelChains = useMemo(
    () => levelChainsFromResponse(providerDefaults),
    [providerDefaults],
  );
  const resolvedLevelChains = useMemo(() => {
    if (!library) return defaultLevelChains;
    if (currentChain === undefined) return {};
    return mergeChainWithDefaults(levelChainsFromResponse(currentChain), defaultLevelChains, type);
  }, [currentChain, defaultLevelChains, library, type]);
  const chainEdited = edit.levelChains !== undefined || edit.localMetadata !== undefined;
  const withEdit = (chains: Record<string, LevelChainItem[]>) => {
    const edited = { ...chains, ...edit.levelChains };
    return edit.localMetadata === undefined
      ? edited
      : setLocalMetadataEnabled(edited, edit.localMetadata);
  };
  const activeLevelChains = withEdit(resolvedLevelChains);
  // The chain editor has nothing truthful to show until the server chain (for
  // an existing library) and the type's defaults have arrived; local edits
  // always render immediately.
  const chainLoading =
    !chainEdited && (defaultsLoading || (library !== null && currentChain === undefined));

  function toggleTrailerKind(kind: string) {
    set("trailerKinds")(
      trailerKinds.includes(kind)
        ? trailerKinds.filter((k) => k !== kind)
        : [...trailerKinds, kind],
    );
  }

  // reorderLevel and toggleLevelProvider act on a level's remote providers;
  // the local metadata entry stays first and follows its own switch.
  function reorderLevel(level: string, remote: LevelChainItem[]) {
    const items = activeLevelChains[level] ?? [];
    set("levelChains")({ ...edit.levelChains, [level]: withLocalFirst(items, remote) });
  }

  function toggleLevelProvider(level: string, remoteIndex: number) {
    const remote = (activeLevelChains[level] ?? []).filter((item) => !item.local);
    remote[remoteIndex] = { ...remote[remoteIndex]!, enabled: !remote[remoteIndex]!.enabled };
    reorderLevel(level, remote);
  }

  const remoteChains = remoteLevelChains(activeLevelChains);
  const localMetadataEntries = Object.values(activeLevelChains)
    .flat()
    .filter((item) => item.local);

  /**
   * The settings' part of a create or update request. One left out is as saved,
   * or for a new library as in NEW_LIBRARY_DEFAULTS.
   */
  function settingsBody(): Partial<CreateLibraryRequest> {
    const body: Partial<CreateLibraryRequest> = {
      metadata_language: metadataLanguage,
      auto_translate_metadata: autoTranslateMetadata,
      chapter_thumbnails_enabled: settingSupport.chapterThumbnails && chapterThumbnailsEnabled,
      intro_detection_enabled: settingSupport.introDetection && introDetectionEnabled,
      trailer_kinds: settingSupport.trailers ? trailerKinds : [],
      realtime_monitoring: realtimeMonitoring,
    };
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
    // Sent only when it changes, so a save made without the card (the server
    // has dialogue off, or an older server lacks the field) never clears consent.
    const dialogue = settingSupport.dialogue && dialogueEnabled;
    if (dialogue !== savedDialogue) {
      body.dialogue_processing_enabled = dialogue;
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
    return body;
  }

  return {
    library,
    settingSupport,
    metadataLanguage,
    setMetadataLanguage: set("metadataLanguage"),
    // Whether saving queues a refresh for the language. The server compares the
    // same way, and that refresh skips books, which have no TMDB, TVDB or IMDb ID,
    // and fails for a library that is off.
    metadataLanguageChanged:
      !!library &&
      enabled &&
      settingSupport.trailers &&
      metadataLanguage.trim().toLowerCase() !== savedMetadataLanguage.trim().toLowerCase(),
    autoTranslateMetadata,
    setAutoTranslateMetadata: set("autoTranslateMetadata"),
    chapterThumbnailsEnabled,
    setChapterThumbnailsEnabled: set("chapterThumbnailsEnabled"),
    trickplayEnabled,
    setTrickplayEnabled: set("trickplayEnabled"),
    trickplayGenerate,
    setTrickplayGenerate: set("trickplayGenerate"),
    dialogueEnabled,
    setDialogueEnabled: set("dialogueEnabled"),
    boxSetsEnabled,
    setBoxSetsEnabled: set("boxSetsEnabled"),
    boxSetMinMovies,
    setBoxSetMinMovies: set("boxSetMinMovies"),
    boxSetsInSearch,
    setBoxSetsInSearch: set("boxSetsInSearch"),
    introDetectionEnabled,
    setIntroDetectionEnabled: set("introDetectionEnabled"),
    trailerKinds,
    toggleTrailerKind,
    realtimeMonitoring,
    setRealtimeMonitoring: set("realtimeMonitoring"),
    // The order shows follow: the saved choice, else the first remote
    // provider the episode chain runs (what the server falls back to).
    episodeOrderProvider:
      episodeOrderChoice || episodeChainProvider(remoteChains["episode"] ?? []) || "tvdb",
    episodeOrderChanged: !!library && episodeOrderChoice !== savedEpisodeOrderProvider,
    setEpisodeOrderProvider: set("episodeOrderProvider"),
    contentLevels: contentLevelsForType(type),
    activeLevelChains,
    remoteLevelChains: remoteChains,
    chainLoading,
    reorderLevel,
    toggleLevelProvider,
    hasLocalMetadata: localMetadataEntries.length > 0,
    // On when any level reads local files; the switch sets every level.
    localMetadataEnabled: localMetadataEntries.some((item) => item.enabled),
    toggleLocalMetadata: set("localMetadata"),
    hasMetadataProviders: hasChainProviders(activeLevelChains),
    hasRemoteProviders: hasChainProviders(remoteChains),
    settingsBody,
    /** The provider order to save, or undefined while it is the server's own. */
    providersBody: chainEdited ? buildProviderChainBody(activeLevelChains) : undefined,
    /**
     * The same over the chain a library has now. Saving replaces every level, so
     * the ones not changed here must be the current ones.
     */
    providersBodyOver: (chain: LibraryProviderChainResponse) =>
      buildProviderChainBody(
        withEdit(mergeChainWithDefaults(levelChainsFromResponse(chain), defaultLevelChains, type)),
      ),
  };
}

export type LibrarySettingsController = ReturnType<typeof useLibrarySettings>;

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
