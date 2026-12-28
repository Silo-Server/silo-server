import { useMemo } from "react";
import type {
  CastMember,
  CrewMember,
  RequestMediaCastMember,
  RequestMediaDetail,
  RequestMediaResult,
  RequestMediaSeason,
} from "@/api/types";
import CastCarousel from "@/components/CastCarousel";
import PageBack from "@/components/PageBack";
import { tmdbRating } from "@/components/ratings/ratings";
import { MoreLikeThisRow } from "@/components/RecommendationGrid";
import RequestPosterCard from "@/components/RequestPosterCard";
import { useWatchlistTitleToggle } from "@/hooks/useWatchlistTitleToggle";
import { seasonDisplayName } from "@/lib/seasonLabels";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { formatRequestSeasonMeta, seasonHasAired, tmdbImageURL } from "@/lib/mediaRequests";
import DetailHero from "./DetailHero";
import DetailLayout, { DetailSection } from "./DetailLayout";
import HeroCrewLine from "./components/HeroCrewLine";
import MetadataBadges from "./components/MetadataBadges";
import RequestActionBar from "./components/RequestActionBar";
import ScoreRow from "./components/ScoreRow";
import { SeasonRail } from "./SeasonRail";
import { useT } from "@/i18n";

interface ExternalTitleContentProps {
  item: RequestMediaDetail;
  /** Passed through to RequestActionBar: opens the library's copy. */
  libraryHref?: string;
}

/**
 * A movie or series known only from TMDB, laid out like a library title with
 * request actions in place of playback. TMDB supplies no thumbhash, so the
 * page keeps the default ambient tint.
 */
export default function ExternalTitleContent({ item, libraryHref }: ExternalTitleContentProps) {
  const t = useT();
  const isSeries = item.media_type === "series";
  const cast = useMemo(() => castFromTMDB(item.cast ?? []), [item.cast]);
  const crew = useMemo(
    () => crewFromTMDB(isSeries ? (item.creators ?? []) : item.director ? [item.director] : []),
    [isSeries, item.creators, item.director],
  );
  const recommendations = item.recommendations ?? [];
  const tmdbScore = tmdbRating(item.vote_average);
  const tmdbRatings = tmdbScore ? [tmdbScore] : [];

  return (
    <DetailLayout
      hero={
        <DetailHero
          title={item.title}
          topNav={<PageBack to="/requests" />}
          context={isSeries ? t("web.detail.hero.typeSeries") : t("web.detail.hero.typeMovie")}
          studioLabel={pickStudioLabel(item)}
          backdropUrl={tmdbImageURL(item.backdrop_path, "original") ?? undefined}
          posterUrl={tmdbImageURL(item.poster_path, "w500") ?? undefined}
          tagline={item.tagline || undefined}
          metadata={
            <MetadataBadges
              year={yearLabel(item)}
              contentRating={item.content_rating || undefined}
              duration={!isSeries && item.runtime ? formatRuntimeMinutes(item.runtime) : undefined}
              seasonCount={isSeries ? item.number_of_seasons || undefined : undefined}
              episodeCount={isSeries ? item.number_of_episodes || undefined : undefined}
              status={isSeries ? item.status || undefined : undefined}
            />
          }
          scoreRow={<ScoreRow ratings={tmdbRatings} tmdbVoteCount={item.vote_count} />}
          overview={item.overview}
          crewLine={
            <HeroCrewLine
              crew={crew}
              genres={item.genres}
              jobLabel={isSeries ? t("web.detail.overview.createdBy") : undefined}
            />
          }
          actions={<RequestActionBar item={item} libraryHref={libraryHref} />}
        />
      }
    >
      {isSeries && (item.seasons?.length ?? 0) > 0 && <TitleSeasons seasons={item.seasons!} />}

      {cast.length > 0 && (
        <DetailSection title={t("web.detail.sections.cast")}>
          <CastCarousel cast={cast} />
        </DetailSection>
      )}

      {recommendations.length > 0 && <TitleRecommendations items={recommendations} />}
    </DetailLayout>
  );
}

/** A series' seasons with what the library has and what is requested, like the library's season row. */
function TitleSeasons({ seasons }: { seasons: RequestMediaSeason[] }) {
  return (
    <SeasonRail count={seasons.length}>
      {seasons.map((season) => {
        const name = seasonDisplayName(season.season_number);
        const poster = tmdbImageURL(season.poster_path);
        return (
          <li key={season.season_number} className="embla__slide w-[160px] shrink-0 sm:w-[170px]">
            <div className="media-card-image relative aspect-[2/3] overflow-hidden rounded-xl">
              {poster ? (
                <img
                  src={poster}
                  alt={name}
                  className="h-full w-full object-cover"
                  loading="lazy"
                  decoding="async"
                />
              ) : (
                <div className="text-muted-foreground bg-surface flex h-full items-center justify-center p-4 text-center text-sm font-medium">
                  {name}
                </div>
              )}
            </div>
            <p
              dir="auto"
              className="bidi-text truncate px-0.5 pt-2.5 text-[0.8125rem] font-semibold"
            >
              {name}
            </p>
            <p className="text-muted-foreground truncate px-0.5 text-xs">
              {formatRequestSeasonMeta(season)}
            </p>
            <SeasonStatus season={season} />
          </li>
        );
      })}
    </SeasonRail>
  );
}

/** Where a season stands: in the library, requested, or not out yet. */
function SeasonStatus({ season }: { season: RequestMediaSeason }) {
  const t = useT();
  const label =
    season.availability === "available"
      ? t("web.requests.seasons.inLibrary")
      : season.requested
        ? t("web.requests.seasons.requested")
        : season.availability === "partial"
          ? t("web.requests.seasons.partlyInLibrary")
          : seasonHasAired(season)
            ? null
            : season.air_date && season.episode_count > 0
              ? t("web.requests.seasons.notAired")
              : t("web.requests.seasons.notAnnounced");
  if (!label) return null;
  return (
    <span className="text-muted-foreground mt-0.5 block shrink-0 px-0.5 text-xs whitespace-nowrap">
      {label}
    </span>
  );
}

/** "More Like This" for a TMDB title: request cards linking to each title's page. */
function TitleRecommendations({ items }: { items: RequestMediaResult[] }) {
  const watchlist = useWatchlistTitleToggle();
  return (
    <MoreLikeThisRow
      items={items}
      itemKey={(item) => `${item.media_type}-${item.tmdb_id}`}
      renderItem={(item) => (
        <RequestPosterCard
          fluid
          item={item}
          onToggleWatchlist={watchlist.enabled ? () => watchlist.toggle(item) : undefined}
          isWatchlistPending={watchlist.isPending(item)}
        />
      )}
    />
  );
}

function castFromTMDB(cast: RequestMediaCastMember[]): CastMember[] {
  return cast.map((member) => ({
    name: member.name,
    character: member.character ?? "",
    order: member.order,
    person_id: "",
    photo_url: tmdbImageURL(member.profile_path, "w185") ?? undefined,
  }));
}

/**
 * TMDB names a movie's director and a series' creators without person IDs,
 * so the crew line shows them unlinked. Both go in as Director credits, which
 * the crew line leads with by default; a series labels them "Created by".
 */
function crewFromTMDB(names: string[]): CrewMember[] {
  return names.map((name) => ({ name, job: "Director", person_id: "" }));
}

/** A series spans its air years the way the library's series page shows them. */
function yearLabel(item: RequestMediaDetail): string | undefined {
  if (item.media_type === "series") {
    const firstYear = item.first_air_date?.slice(0, 4);
    const lastYear = item.last_air_date?.slice(0, 4);
    if (firstYear) {
      return lastYear && lastYear !== firstYear ? `${firstYear}–${lastYear}` : firstYear;
    }
  }
  return item.year ? String(item.year) : undefined;
}

function pickStudioLabel(item: RequestMediaDetail): string | undefined {
  if (item.media_type === "series" && item.networks && item.networks.length > 0) {
    return item.networks[0];
  }
  if (item.production_companies && item.production_companies.length > 0) {
    return item.production_companies[0];
  }
  return undefined;
}
