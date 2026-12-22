import { useState } from "react";
import {
  queryOptions,
  useQuery,
  useMutation,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import { toast } from "sonner";
import { t } from "@/i18n";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import { V2ProblemError } from "@/api/v2/request";
import {
  fetchAdminSections,
  fetchAdminSectionCapabilities,
  deleteAdminSection,
  restoreAdminSections,
  restoreLibraryPages,
  type AdminSectionDeleteTarget,
} from "@/api/adminSections";
import { sectionFromV2 } from "@/api/v2/catalog";
import type {
  HomeLayoutResponse,
  LibraryLayoutResponse,
  HomeSectionItemsResponse,
  SectionOverride,
  SettingsSectionEntry,
} from "@/api/types";
import type { components } from "@/api/v2/schema";
import { v2, type V2Query } from "@/api/v2/request";
import { sectionKeys } from "./keys";
import { invalidateAdminCollectionQueries } from "./collectionSurfaceRefresh";
import { artworkQuery, rowDrawsBackdrops, type ArtworkWidthQuery } from "@/lib/artworkWidths";
import { HOME_ROW_ITEM_LIMIT, homeRowItemLimit, homeRowResponse } from "./homeRowLimit";
import { runBulkDelete, type BulkDeleteProgress } from "./bulkDelete";

/**
 * Home section data outlives the default client-wide gcTime on purpose.
 *
 * The layout query loses its observer the moment home unmounts, and the section
 * items are fetched observer-less through `queryClient.fetchQuery`, so the
 * 10 minute default evicts everything home needs mid-session and the next visit
 * repaints the whole skeleton grid. Keeping the entries for an hour makes a
 * return render from cache; invalidation still drives real refreshes.
 */
export const HOME_SECTION_STALE_TIME = 10 * 60 * 1000;
export const HOME_SECTION_GC_TIME = 60 * 60 * 1000;

/** The scope of a profile's section overrides, as the v2 contract enumerates it. */
export type ProfileSectionScope = NonNullable<V2Query<"GET /api/v2/profile/sections">["scope"]>;

export interface SaveOverridesRequest {
  scope: ProfileSectionScope;
  library_id?: string;
  overrides: SectionOverride[];
  /**
   * The id of every row the editor showed plus every profile-built row it
   * deleted. With it the server replaces only the saved overrides of these rows
   * and of the rows `overrides` names, and keeps every other one. Absent, the
   * save replaces the whole page.
   */
  listed_ids?: string[];
  /** The profile to write as, when it must not follow a later profile switch. */
  profileContext?: ProfileRequestContextSnapshot;
}

/**
 * Projects the stored v2 overrides onto the `SectionOverride` shape the home
 * screen editor reads and writes back: null members become absent ones.
 */
export function profileSectionOverridesFromV2(
  items: components["schemas"]["SectionOverride"][],
): SectionOverride[] {
  return items.map((override) => ({
    id: override.id || undefined,
    section_id: override.section_id || undefined,
    position: override.position ?? undefined,
    hidden: override.hidden,
    removed: override.removed,
    section_type: override.section_type || undefined,
    title: override.title || undefined,
    featured: override.featured ?? undefined,
    item_limit: override.item_limit ?? undefined,
    config: override.config,
  }));
}

/**
 * Rows whose items ride along with the home layout. They cover what the first
 * screen shows, so the first rows paint without waiting on a second round
 * trip; the server leaves out any row that is not ready in time and Home
 * fetches those, and every later row, on its own.
 */
const HOME_LAYOUT_INCLUDED_ROWS = 3;

/**
 * The home layout query. Rows the server included, capped at
 * HOME_ROW_ITEM_LIMIT cards, are written into their own item caches before the
 * layout resolves, so Home finds them already loaded and does not request them
 * again. A featured row that holds more cards than the cap is left out: the
 * hero shows every card of its row, so Home reads it whole.
 */
export function homeLayoutQueryOptions(queryClient: QueryClient) {
  return queryOptions({
    queryKey: sectionKeys.homeLayout(),
    queryFn: async ({ signal }): Promise<HomeLayoutResponse> => {
      const artwork = artworkQuery("homeLayout");
      const layout = await fetchHomeLayout(artwork, signal);
      for (const section of layout.included_sections) {
        // The layout's backdrops are hero-sized. A row of wide cards loads
        // its own at card size rather than drawing those. An empty row has no
        // backdrops, and seeding it keeps Home from drawing it as loading,
        // then removing it and moving every row below.
        if (
          artwork.backdrop_width &&
          !section.featured &&
          rowDrawsBackdrops(section.section_type) &&
          section.items.length > 0
        ) {
          continue;
        }
        const row = homeRowResponse(section);
        if (row.partial && section.featured) continue;
        const queryKey = sectionKeys.homeItems(section.id);
        // A row the viewer has already completed or read whole past the cap
        // keeps that entry, left stale, so Home rereads it whole instead of
        // shrinking it.
        const cached = queryClient.getQueryData<HomeSectionItemsResponse>(queryKey);
        if (!section.featured && homeRowItemLimit(false, cached) === undefined) continue;
        // setQueryData alone would create the entry with the client's default
        // gcTime, and Home never fetches a fresh row to raise it.
        queryClient.getQueryCache().build(queryClient, { queryKey, gcTime: HOME_SECTION_GC_TIME });
        queryClient.setQueryData<HomeSectionItemsResponse>(queryKey, row);
      }
      return { sections: layout.sections };
    },
    staleTime: HOME_SECTION_STALE_TIME,
    gcTime: HOME_SECTION_GC_TIME,
  });
}

/**
 * Reads the home layout with its first rows' items, capped at
 * HOME_ROW_ITEM_LIMIT cards. A server that predates item_limit (an older node
 * during a rolling upgrade) answers 422 and is asked again without it, so its
 * included rows come whole. One that also predates include_items, or allows
 * fewer rows, answers 422 again; the layout is then read alone and Home loads
 * every row itself. The layout alone carries no artwork, so that read sends no
 * widths either.
 */
async function fetchHomeLayout(
  artwork: ArtworkWidthQuery,
  signal?: AbortSignal,
): Promise<V2HomeLayout> {
  const included = { include_items: HOME_LAYOUT_INCLUDED_ROWS, ...artwork };
  try {
    return await v2("GET /api/v2/home/layout", {
      query: { ...included, item_limit: HOME_ROW_ITEM_LIMIT },
      signal,
    });
  } catch (error) {
    if (!isUnprocessable(error)) throw error;
  }
  try {
    return await v2("GET /api/v2/home/layout", { query: included, signal });
  } catch (error) {
    if (!isUnprocessable(error)) throw error;
  }
  const layout = await v2("GET /api/v2/home/layout", { signal });
  return { ...layout, included_sections: [] };
}

type V2HomeLayout = components["schemas"]["HomeLayout"];

function isUnprocessable(error: unknown): boolean {
  return error instanceof V2ProblemError && error.status === 422;
}

export function useHomeLayout(enabled = true) {
  const queryClient = useQueryClient();
  return useQuery({ ...homeLayoutQueryOptions(queryClient), enabled });
}

interface SectionItemsOptions {
  signal?: AbortSignal;
  /** The section draws as the hero, so its backdrops load at hero size. */
  featured?: boolean;
  /** Read at most this many cards (see homeRowLimit). */
  itemLimit?: number;
}

/**
 * Fetches one home section with its items, at most `itemLimit` of them when
 * set (see homeRowLimit). Answers in the same `{ section }` shape as the
 * library section fetch so the section caches and refresh helpers treat both
 * alike. A server that predates item_limit (an older node during a rolling
 * upgrade) answers 422; the row is then read whole.
 */
export async function fetchHomeSectionItems(
  sectionId: string,
  options?: SectionItemsOptions,
): Promise<HomeSectionItemsResponse> {
  const read = (itemLimit?: number) =>
    v2("GET /api/v2/home/sections/{id}/items", {
      path: { id: sectionId },
      query: {
        ...artworkQuery(options?.featured ? "hero" : "row"),
        ...(itemLimit === undefined ? {} : { item_limit: itemLimit }),
      },
      signal: options?.signal,
    }).then(homeRowResponse);
  try {
    return await read(options?.itemLimit);
  } catch (error) {
    const rejected = error instanceof V2ProblemError && error.status === 422;
    if (options?.itemLimit === undefined || !rejected) throw error;
    return read();
  }
}

/**
 * Fetches one library section with its items. Answers in the same
 * `{ section }` shape as the home section fetch so the section caches and
 * refresh helpers treat both alike.
 */
export function fetchLibrarySectionItems(
  libraryId: number,
  sectionId: string,
  options?: SectionItemsOptions,
): Promise<HomeSectionItemsResponse> {
  return v2("GET /api/v2/library/{id}/sections/{section_id}/items", {
    path: { id: String(libraryId), section_id: sectionId },
    query: artworkQuery(options?.featured ? "hero" : "row"),
    signal: options?.signal,
  }).then((section) => ({ section: sectionFromV2(section) }));
}

/** A library's Recommended layout: its rows' stored titles, without items. */
export function libraryLayoutQuery(libraryId: number) {
  return queryOptions({
    queryKey: sectionKeys.libraryLayout(libraryId),
    queryFn: ({ signal }): Promise<LibraryLayoutResponse> =>
      v2("GET /api/v2/library/{id}/layout", { path: { id: String(libraryId) }, signal }).then(
        (layout) => ({ sections: layout.sections }),
      ),
    staleTime: 5 * 60 * 1000,
  });
}

/**
 * A library's Recommended layout. LibraryPage starts the read while it waits
 * for the saved page state and refetches a failed read when the tab is shown
 * again, so LibraryRecommended passes `retryOnMount: false` and shows a
 * failure that landed before it mounted instead of starting a second deadline.
 * The sidebar also reads it to name section pins.
 */
export function useLibraryLayout(
  libraryId: number,
  options?: { enabled?: boolean; retryOnMount?: boolean },
) {
  return useQuery({
    ...libraryLayoutQuery(libraryId),
    enabled: libraryId > 0 && (options?.enabled ?? true),
    retryOnMount: options?.retryOnMount,
  });
}

/** One page's admin rows, as the Home rows pages read them. */
export function adminSectionsQuery(scope: string, libraryId?: number) {
  return queryOptions({
    queryKey: sectionKeys.adminList(scope, libraryId),
    queryFn: ({ signal }) => fetchAdminSections(scope, libraryId, signal),
    enabled: scope !== "library" || Boolean(libraryId),
  });
}

export function useAdminSections(scope: string, libraryId?: number, enabled = true) {
  const query = adminSectionsQuery(scope, libraryId);
  return useQuery({ ...query, enabled: enabled && query.enabled });
}

/** What this server's Home supports, the same for every viewer. */
export function useHomeCapabilities() {
  return useQuery({
    queryKey: ["home-capabilities"],
    queryFn: ({ signal }) => v2("GET /api/v2/home/capabilities", { signal }),
    staleTime: 5 * 60 * 1000,
  });
}

export function useAdminSectionCapabilities() {
  return useQuery({
    queryKey: [...sectionKeys.all, "admin-capabilities"],
    queryFn: fetchAdminSectionCapabilities,
  });
}

export function useDeleteSection() {
  const qc = useQueryClient();
  return useMutation({
    retry: false,
    mutationKey: sectionKeys.adminWrite(),
    mutationFn: deleteAdminSection,
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: sectionKeys.all });
      void invalidateAdminCollectionQueries(qc);
    },
  });
}

export function useDeleteSections() {
  const qc = useQueryClient();
  const [progress, setProgress] = useState<BulkDeleteProgress | null>(null);

  const mutation = useMutation({
    retry: false,
    mutationKey: sectionKeys.adminWrite(),
    onMutate: (targets) => {
      setProgress({ completed: 0, total: new Set(targets.map((target) => target.id)).size });
    },
    mutationFn: async (targets: AdminSectionDeleteTarget[]) => {
      const byID = new Map(targets.map((target) => [target.id, target]));
      const deletedIds: string[] = [];
      const failedIds: string[] = [];
      const result = await runBulkDelete(
        [...byID.keys()],
        async (id) => {
          try {
            await deleteAdminSection(byID.get(id)!);
            deletedIds.push(id);
          } catch (error) {
            if (error instanceof V2ProblemError && error.status === 404) deletedIds.push(id);
            else failedIds.push(id);
            throw error;
          }
        },
        (error) => (error instanceof V2ProblemError && error.status === 404 ? "deleted" : "failed"),
        setProgress,
      );
      return { ...result, deletedIds, failedIds };
    },
    onSuccess: async ({ requested, deleted, failed, firstError }) => {
      if (failed === 0) {
        toast.success(
          t("web.admin.common.sections.deleted", { count: deleted, count_text: deleted }),
        );
      } else if (deleted > 0) {
        toast.warning(
          t("web.admin.common.sections.partiallyDeleted", {
            count: requested,
            count_text: requested,
            deleted: deleted,
          }),
          {
            description: firstError,
          },
        );
      } else {
        toast.error(
          t("web.admin.common.sections.deleteFailed", {
            count: failed,
            count_text: failed,
          }),
          {
            description: firstError,
          },
        );
      }
      await Promise.all([
        qc.invalidateQueries({ queryKey: sectionKeys.all }),
        invalidateAdminCollectionQueries(qc),
      ]);
    },
    onSettled: () => {
      setProgress(null);
    },
  });

  return { ...mutation, progress };
}

function sectionScopeQuery(scope: ProfileSectionScope, libraryId?: string | number) {
  return { scope, library_id: libraryId ? String(libraryId) : undefined };
}

/** The cache key of one page's rows as this profile sees them, in order. */
export function profileSectionSettingsKey(scope: ProfileSectionScope, libraryId?: number) {
  return sectionKeys.profileOverrides(scope, libraryId ? String(libraryId) : undefined);
}

/** One page's rows as this profile sees them, in order, hidden ones included. */
export async function fetchProfileSectionSettings(
  scope: ProfileSectionScope,
  libraryId?: number,
  signal?: AbortSignal,
): Promise<{ sections: SettingsSectionEntry[] }> {
  const settings = await v2("GET /api/v2/profile/sections/settings", {
    query: sectionScopeQuery(scope, libraryId),
    signal,
  });
  return { sections: settings.items };
}

export function useProfileSectionSettings(scope: ProfileSectionScope, libraryId?: number) {
  return useQuery({
    queryKey: profileSectionSettingsKey(scope, libraryId),
    queryFn: () => fetchProfileSectionSettings(scope, libraryId),
  });
}

export function useProfileSectionOverrides(scope: ProfileSectionScope, libraryId?: number) {
  return useQuery({
    queryKey: sectionKeys.profileOverridesRaw(scope, libraryId ? String(libraryId) : undefined),
    queryFn: async (): Promise<{ overrides: SectionOverride[] }> => {
      const overrides = await v2("GET /api/v2/profile/sections", {
        query: sectionScopeQuery(scope, libraryId),
      });
      return { overrides: profileSectionOverridesFromV2(overrides.items) };
    },
  });
}

/**
 * Replaces the profile's overrides for one page. Not retry-safe and unguarded
 * (last write wins), so callers serialize their own saves and refetch after.
 */
export function replaceProfileSectionOverrides(data: SaveOverridesRequest) {
  return v2("PUT /api/v2/profile/sections", {
    query: sectionScopeQuery(data.scope, data.library_id),
    body: { overrides: data.overrides, listed_ids: data.listed_ids },
    profileContext: data.profileContext,
  });
}

/** Drops every override the profile saved for one page. */
export function resetProfileSectionOverrides(params: {
  scope: ProfileSectionScope;
  libraryId?: string;
  profileContext?: ProfileRequestContextSnapshot;
}) {
  return v2("DELETE /api/v2/profile/sections", {
    query: sectionScopeQuery(params.scope, params.libraryId),
    profileContext: params.profileContext,
  });
}

export type ProfileSectionUpdates = components["schemas"]["ProfileSectionUpdates"];

/** What this server's profile sections support; an older server answers fewer flags. */
export function useProfileSectionFlags() {
  return useQuery({
    queryKey: ["profile-section-flags"],
    queryFn: ({ signal }) => v2("GET /api/v2/profile/sections/flags", { signal }),
    staleTime: 5 * 60 * 1000,
  });
}

/** Whether the server's rows still reach this profile and, while they don't, what waits. */
export function profileSectionUpdatesQuery() {
  return queryOptions({
    queryKey: sectionKeys.profileUpdates(),
    queryFn: ({ signal }) => v2("GET /api/v2/profile/section-updates", { signal }),
  });
}

/** Turns the server's rows and edits on or off for one profile, on every page. */
export function saveProfileSectionUpdates(
  enabled: boolean,
  profileContext: ProfileRequestContextSnapshot,
) {
  return v2("PUT /api/v2/profile/section-updates", { body: { enabled }, profileContext });
}

/**
 * Restores one page over its captured version; a 412 there stops before any
 * other page changes. Then restores `alsoLibraryIds` and returns their failures.
 */
export function useRestoreDefaultSections() {
  const qc = useQueryClient();
  return useMutation({
    retry: false,
    mutationKey: sectionKeys.adminWrite(),
    mutationFn: async ({
      alsoLibraryIds = [],
      ...page
    }: Parameters<typeof restoreAdminSections>[0] & { alsoLibraryIds?: readonly number[] }) => {
      await restoreAdminSections(page);
      return restoreLibraryPages(alsoLibraryIds, page.reset_profiles);
    },
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: sectionKeys.all });
    },
  });
}
