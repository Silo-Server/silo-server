import type {
  DiscoverBrandCard,
  DiscoverBrowseKind,
  DiscoverBrowseResponse,
  RequestDiscoverLayout,
  RequestDiscoverySection,
  RequestMediaDetail,
  RequestMediaPage,
  RequestMediaResult,
  RequestMediaType,
  RequestSearchMediaType,
} from "@/api/types";
import { v2 } from "@/api/v2/request";
import type { components } from "@/api/v2/schema";

type Schemas = components["schemas"];

function mediaResultFromV2(r: Schemas["RequestMediaResult"]): RequestMediaResult {
  return r as RequestMediaResult;
}

export function searchRequestMediaV2(
  mediaType: RequestSearchMediaType,
  q: string,
  page: number,
  signal?: AbortSignal,
): Promise<RequestMediaPage> {
  return v2("GET /api/v2/requests/search", {
    query: { q, media_type: mediaType, page },
    signal,
  }).then((p) => ({ ...p, results: p.results.map(mediaResultFromV2) }));
}

export function getRequestMediaDetailV2(
  mediaType: RequestMediaType,
  tmdbID: number,
): Promise<RequestMediaDetail> {
  return v2("GET /api/v2/requests/detail/{media_type}/{tmdb_id}", {
    path: { media_type: mediaType, tmdb_id: tmdbID },
  }).then(
    (d) =>
      ({
        ...d,
        recommendations: d.recommendations.map(mediaResultFromV2),
      }) as RequestMediaDetail,
  );
}

function discoverSectionFromV2(s: Schemas["DiscoverSection"]): RequestDiscoverySection {
  return { ...s, results: s.results.map(mediaResultFromV2) };
}

export function listDiscoverSectionsV2(): Promise<RequestDiscoverLayout> {
  return v2("GET /api/v2/requests/discover").then((c) => ({
    rows: c.row_order,
    sections: c.items.map(discoverSectionFromV2),
  }));
}

export function getDiscoverRowV2(rowID: string, page: number): Promise<RequestDiscoverySection> {
  return v2("GET /api/v2/requests/discover/rows/{row_id}", {
    path: { row_id: rowID },
    query: { page },
  }).then(discoverSectionFromV2);
}

function brandsFromV2(c: Schemas["DiscoverBrandCollection"]): DiscoverBrandCard[] {
  return c.items;
}

export function listDiscoverStudiosV2(): Promise<DiscoverBrandCard[]> {
  return v2("GET /api/v2/requests/discover/studios").then(brandsFromV2);
}

export function listDiscoverNetworksV2(): Promise<DiscoverBrandCard[]> {
  return v2("GET /api/v2/requests/discover/networks").then(brandsFromV2);
}

export function listDiscoverGenresV2(): Promise<DiscoverBrandCard[]> {
  return v2("GET /api/v2/requests/discover/genres").then(brandsFromV2);
}

export function browseDiscoverV2(args: {
  kind: DiscoverBrowseKind;
  slug: string;
  mediaType?: RequestMediaType;
  sort: "popularity" | "vote_average" | "release_date";
  page: number;
}): Promise<DiscoverBrowseResponse> {
  const { kind, slug, mediaType, sort, page } = args;
  const query = { sort, page };
  const request =
    kind === "genre"
      ? v2("GET /api/v2/requests/discover/browse/genre/{slug}", {
          path: { slug },
          query: { ...query, media_type: mediaType ?? "movie" },
        })
      : kind === "network"
        ? v2("GET /api/v2/requests/discover/browse/network/{slug}", { path: { slug }, query })
        : v2("GET /api/v2/requests/discover/browse/studio/{slug}", { path: { slug }, query });
  return request.then(({ kind: k, media_type, sort: s, ...rest }) => ({
    ...rest,
    kind: k as DiscoverBrowseKind,
    media_type: media_type as RequestMediaType,
    sort: s as DiscoverBrowseResponse["sort"],
    results: rest.results.map(mediaResultFromV2),
  }));
}
