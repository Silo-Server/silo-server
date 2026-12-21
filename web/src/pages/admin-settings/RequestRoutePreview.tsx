import { isLegacyArr } from "@/lib/adminRequestRouterLegacy";
import { useId, useState } from "react";
import { ChevronRight, Search } from "lucide-react";

import type { RequestIntegration } from "@/api/types";
import type {
  RequestRoute,
  RequestRoutePreview as RoutePreview,
  RequestRoutePreviewTier,
  RequestRouteTitle,
} from "@/api/v2/adminRequests";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useDebounce } from "@/hooks/useDebounce";
import {
  useAdminRequestRoutePreview,
  useRequestIntegrationOptions,
  useRequestRouteTitles,
} from "@/hooks/queries/admin/requests";
import { useT, type Translate } from "@/i18n";

import type { RoutingScope } from "./RequestRuleEditor";
import {
  destinationSentence,
  factsSentence,
  serverOverrideFields,
  traceLine,
  type RoutingNames,
} from "./requestRoutingModel";
import type { RequestRouterInstallation } from "./requestServerModel";

const MAX_RESULTS = 6;
const ANYONE = "__anyone__";

/**
 * Standard routing's route: the server makes one per media type for the
 * preview, not stored and not in the list.
 */
function isStandardRoute(routeId: string | undefined): boolean {
  return Boolean(routeId?.startsWith("standard-"));
}

/** Whether a tier was decided by Everything else. */
function decidedByFallback(preview: RoutePreview, routeId: string | undefined): boolean {
  if (!routeId || isStandardRoute(routeId)) return false;
  if (preview.rules.some((rule) => !rule.is_fallback && rule.route_id === routeId)) return false;
  return Boolean(preview.rules.find((rule) => rule.route_id === routeId)?.is_fallback);
}

/** Which rule decided a tier, as "rule 1, Anime", "Everything else" or "Standard". */
function deciderLabel(
  t: Translate,
  preview: RoutePreview,
  routeId: string | undefined,
): string | undefined {
  if (!routeId) return undefined;
  if (isStandardRoute(routeId)) return t("web.admin.settings.requests.preview.deciderStandard");
  const rules = preview.rules.filter((rule) => !rule.is_fallback);
  const index = rules.findIndex((rule) => rule.route_id === routeId);
  if (index !== -1) {
    return t("web.admin.settings.requests.preview.deciderRule", {
      number: index + 1,
      rule: rules[index]!.route_name,
    });
  }
  return decidedByFallback(preview, routeId)
    ? t("web.admin.settings.requests.shared.everythingElse")
    : undefined;
}

function TierLine({
  label,
  tier,
  preview,
  servers,
  installations,
}: {
  label: string;
  tier: RequestRoutePreviewTier;
  preview: RoutePreview;
  servers: readonly RequestIntegration[];
  installations: RequestRouterInstallation[];
}) {
  const t = useT();
  const server = servers.find((candidate) => candidate.id === tier.integration_id);
  const fields = server ? serverOverrideFields(server, installations) : [];
  const needsNames = fields.some(
    (field) => field.dynamic_options && Object.hasOwn(tier.overrides ?? {}, field.key),
  );
  const options = useRequestIntegrationOptions(needsNames && server ? server.id : undefined);
  const decider = deciderLabel(t, preview, tier.route_id);
  let outcome: string;
  if (tier.integration_id) {
    const where = destinationSentence(
      { integration_id: tier.integration_id, overrides: tier.overrides },
      server ? servers : [{ id: tier.integration_id, name: tier.integration_name ?? "" }],
      { options: options.data, fields, legacy: isLegacyArr(server) },
    );
    outcome = decider
      ? t("web.admin.settings.requests.preview.outcomeDecidedBy", { destination: where, decider })
      : where;
  } else if (tier.route_id && tier.quality === "1080p") {
    // No HD server, so HD is skipped; the note says why and who that leaves out.
    outcome = t("web.admin.settings.requests.preview.outcomeNone");
  } else if (isStandardRoute(tier.route_id)) {
    outcome = t("web.admin.settings.requests.preview.outcomeNoUhdServer");
  } else if (tier.route_id) {
    outcome = decidedByFallback(preview, tier.route_id)
      ? t("web.admin.settings.requests.preview.outcomeFallbackNoUhd")
      : t("web.admin.settings.requests.preview.outcomeRuleNoUhd", {
          rule: decider ?? tier.route_name ?? "",
        });
  } else {
    outcome = t("web.admin.settings.requests.preview.outcomeNotSent");
  }
  return (
    <li className="space-y-0.5">
      <p>
        {t("web.admin.settings.requests.preview.tierLine", {
          tier: label,
          outcome,
          label: (chunks) => <span className="font-medium">{chunks}</span>,
        })}
      </p>
      {tier.note && (tier.integration_id || !tier.route_id || tier.quality === "1080p") ? (
        <p
          className={
            tier.integration_id ? "text-warning-label text-xs" : "text-muted-foreground text-xs"
          }
        >
          {tier.note}
        </p>
      ) : null}
    </li>
  );
}

/**
 * Where each copy of a request for a title goes and why: the title's facts,
 * one line per copy, and (open or collapsed) how each rule decided.
 */
export function RoutePreviewResult({
  preview,
  title,
  mediaType,
  servers,
  installations,
  routes,
  names,
  requesterUserId,
  traceOpen = true,
}: {
  preview: RoutePreview;
  /** "Spirited Away (2001)"; omitted where the title is already shown. */
  title?: string;
  mediaType: RequestRoute["media_type"];
  servers: readonly RequestIntegration[];
  installations: RequestRouterInstallation[];
  /** The routes as listed, for each rule's conditions in the explanation. */
  routes: readonly RequestRoute[];
  names: RoutingNames;
  requesterUserId?: number;
  traceOpen?: boolean;
}) {
  const t = useT();
  const [open, setOpen] = useState(traceOpen);
  const traceId = useId();
  const tiers: Record<string, string> = {
    "1080p": t("web.admin.settings.requests.preview.hdVersion"),
    "2160p": t("web.admin.settings.requests.preview.uhdVersion"),
  };
  // Rules are numbered as the list numbers them; Everything else is not.
  const numbers = preview.rules.map(
    (_, index) => preview.rules.slice(0, index + 1).filter((rule) => !rule.is_fallback).length,
  );
  return (
    <div className="space-y-2">
      {title ? <p className="font-medium">{title}</p> : null}
      <p className="text-muted-foreground text-xs">{factsSentence(preview.facts, mediaType)}</p>
      <ul className="list-none space-y-1">
        {preview.jobs?.length
          ? preview.jobs.map((job, index) => {
              const where = job.integration_name || job.integration_id;
              const decider = deciderLabel(t, preview, job.route_id) || job.route_name;
              const label =
                [job.variant, job.quality].filter(Boolean).join(" · ") ||
                t("web.admin.requests.detail.section.request");
              return (
                <li key={index} className="break-words">
                  {t("web.admin.settings.requests.preview.tierLine", {
                    tier: label,
                    outcome: decider
                      ? t("web.admin.settings.requests.preview.outcomeDecidedBy", {
                          destination: where,
                          decider,
                        })
                      : where,
                    label: (chunks) => <span className="font-medium">{chunks}</span>,
                  })}
                </li>
              );
            })
          : preview.tiers.map((tier) => (
              <TierLine
                key={tier.quality}
                label={tiers[tier.quality] ?? tier.quality}
                tier={tier}
                preview={preview}
                servers={servers}
                installations={installations}
              />
            ))}
        {preview.omissions?.map((omission, index) => (
          <li key={`omitted-${index}`} className="text-muted-foreground break-words">
            {t("web.admin.settings.requests.preview.tierLine", {
              tier: omission.variant,
              outcome: t("web.admin.settings.requests.preview.outcomeNotSent"),
              label: (chunks) => <span className="font-medium">{chunks}</span>,
            })}
            <p className="text-xs">{omission.reason}</p>
          </li>
        ))}
      </ul>
      {/* A tier trace cannot explain arbitrary variants or skipped actions. */}
      {!preview.jobs?.length && preview.rules.some((rule) => !isStandardRoute(rule.route_id)) ? (
        <div>
          <button
            type="button"
            aria-expanded={open}
            aria-controls={traceId}
            onClick={() => setOpen((current) => !current)}
            className="text-muted-foreground hover:text-foreground inline-flex items-center gap-1 text-xs font-medium"
          >
            <ChevronRight
              className={`size-3.5 transition-transform ${open ? "rotate-90 rtl:-rotate-90" : ""}`}
              aria-hidden="true"
            />
            {t("web.admin.settings.requests.preview.howDecided")}
          </button>
          {open ? (
            <ol
              id={traceId}
              className="text-muted-foreground mt-1 list-none space-y-0.5 ps-5 text-xs"
            >
              {preview.rules.map((rule, index) => {
                const route = routes.find((candidate) => candidate.id === rule.route_id);
                return (
                  <li key={rule.route_id}>
                    {traceLine(rule, numbers[index]!, route?.conditions, {
                      facts: preview.facts,
                      mediaType,
                      names,
                      requesterUserId,
                    })}
                  </li>
                );
              })}
            </ol>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

/**
 * Try a title: search TMDB, pick who asks, and see which rule a request
 * would match and where each copy would go, with the rules as saved. Works
 * whether or not requests are turned on.
 */
export function RequestRoutePreview({ scope }: { scope: RoutingScope }) {
  const t = useT();
  const { mediaType } = scope;
  const requesterId = useId();
  const searchId = useId();
  const [query, setQuery] = useState("");
  const [picked, setPicked] = useState<RequestRouteTitle | null>(null);
  const [requester, setRequester] = useState(ANYONE);
  const debounced = useDebounce(query, 300);
  const search = useRequestRouteTitles(mediaType, debounced, { enabled: picked === null });
  const requesterUserId = requester === ANYONE ? undefined : Number(requester);
  const preview = useAdminRequestRoutePreview(
    picked ? { mediaType, tmdbId: picked.tmdb_id, requesterUserId } : null,
  );
  const results = (search.data ?? []).slice(0, MAX_RESULTS);
  const searching = picked === null && debounced.trim().length > 1;
  const routes = [...scope.rules, ...(scope.fallback ? [scope.fallback] : [])];

  return (
    <div className="mt-5">
      <div className="grid grid-cols-[minmax(0,1fr)_minmax(6.5rem,32%)] items-end gap-3 sm:grid-cols-[minmax(0,1fr)_12rem]">
        <div className="min-w-0 space-y-1.5">
          <label htmlFor={searchId} className="block text-xs font-medium">
            {t("web.admin.settings.requests.preview.heading")}
          </label>
          <div className="relative">
            <Search
              aria-hidden="true"
              className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
            />
            <Input
              id={searchId}
              type="search"
              placeholder={t("web.admin.settings.requests.preview.search", {
                media_type: mediaType,
              })}
              title={t("web.admin.settings.requests.preview.caption")}
              value={query}
              onChange={(event) => {
                setQuery(event.target.value);
                setPicked(null);
              }}
              className="ps-9"
            />
          </div>
        </div>
        <div className="min-w-0 space-y-1.5">
          <label htmlFor={requesterId} className="block text-xs font-medium">
            {t("web.admin.settings.requests.preview.requestedBy")}
          </label>
          <Select value={requester} onValueChange={setRequester}>
            <SelectTrigger
              id={requesterId}
              className="w-full"
              title={t("web.admin.settings.requests.preview.requesterHint")}
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ANYONE}>
                {t("web.admin.settings.requests.preview.anyone")}
              </SelectItem>
              {scope.lookups.users.map((user) => (
                <SelectItem key={user.id} value={String(user.id)}>
                  {user.username}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      </div>
      {searching ? (
        search.isLoading ? (
          <p className="text-muted-foreground pt-2 text-xs">
            {t("web.admin.settings.requests.preview.searching")}
          </p>
        ) : search.isError ? (
          <p className="text-destructive pt-2 text-xs">
            {search.error instanceof Error
              ? search.error.message
              : t("web.admin.settings.requests.preview.searchFailed")}
          </p>
        ) : results.length === 0 ? (
          <p className="text-muted-foreground pt-2 text-xs">
            {t("web.admin.settings.requests.preview.noMatches")}
          </p>
        ) : (
          <ul
            aria-label={t("web.admin.settings.requests.preview.results")}
            className="flex list-none flex-col items-start gap-0.5 pt-2"
          >
            {results.map((result) => (
              <li key={result.tmdb_id}>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  onClick={() => {
                    setQuery(result.title);
                    setPicked(result);
                  }}
                >
                  {result.title}
                  {result.year ? (
                    <span className="text-muted-foreground">
                      {t("web.admin.settings.requests.preview.resultYear", {
                        year: result.year,
                      })}
                    </span>
                  ) : null}
                </Button>
              </li>
            ))}
          </ul>
        )
      ) : null}

      {picked ? (
        <div
          aria-live="polite"
          className="border-border/70 bg-foreground/[0.02] mt-3 space-y-2 rounded-xl border p-3 text-sm"
        >
          {preview.isPending ? (
            <p className="text-muted-foreground text-xs">
              {t("web.admin.settings.requests.preview.checking")}
            </p>
          ) : preview.isError ? (
            <p className="text-destructive text-xs">
              {preview.error instanceof Error
                ? preview.error.message
                : t("web.admin.settings.requests.preview.failed")}
            </p>
          ) : (
            <RoutePreviewResult
              preview={preview.data}
              title={
                picked.year
                  ? t("web.admin.settings.requests.preview.pickedTitle", {
                      title: picked.title,
                      year: picked.year,
                    })
                  : picked.title
              }
              mediaType={mediaType}
              servers={scope.allServers}
              installations={scope.installations}
              routes={routes}
              names={scope.names}
              requesterUserId={requesterUserId}
            />
          )}
        </div>
      ) : null}
    </div>
  );
}
