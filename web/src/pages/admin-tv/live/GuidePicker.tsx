import { useId, useRef, useState, type ReactNode } from "react";
import { useInfiniteQuery } from "@tanstack/react-query";
import { CircleAlert, CircleOff, RotateCcw, Search } from "lucide-react";
import { toast } from "sonner";

import { adminTvScope, captureAdminTvAuthority, isTvEditConflict } from "@/api/v2/adminTv";
import {
  listAdminTvGuideChannels,
  putAdminTvChannelGuide,
  type AdminTvChannelGuideBody,
  type AdminTvGuideSource,
  type AdminTvSourceChannel,
} from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useDebounce } from "@/hooks/useDebounce";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { useSingleFlight } from "../useGuardedEditor";
import { SUGGESTION_REASON, useGuideSuggestions, type GuideOffer } from "./guideSuggestions";
import { hasGuide } from "./liveLogic";

const ALL_GUIDES = "\u0000all";
/** With more guides on than this, one is searched at a time: a search asks each guide on its own. */
const SEARCH_ALL_UP_TO = 20;
/** Where the search looks, as last chosen: it stays for the next channel. */
let lastGuide = ALL_GUIDES;
/** Where each guide's next page starts; no cursor for its first. */
type Cursors = Record<string, string | undefined>;
/** Rows are told apart by their fill, not by an outline. */
const ROW = "bg-foreground/6 flex w-full items-center gap-3 rounded-xl px-3 py-2 text-start";
// Short enough that what is under it stays in view where the picker has little room.
const LIST =
  "max-h-[min(18rem,max(8rem,calc(var(--radix-popover-content-available-height)-16rem)))] space-y-1.5 overflow-y-auto overscroll-contain";

/**
 * A channel's guide cell: what the channel's guide is, as a button that opens
 * the guide channels the server suggests for it, best first, each mapped in
 * one click; and above them a search of the guides for one it did not suggest.
 * A pick writes the channel's guide alone, under its validator; the
 * placeholder length stays as set. Only guide sources that are on are offered
 * or searched: one that is off is never refreshed. The cell's name is what it
 * shows, then what it does.
 */
export function GuidePicker({
  channel,
  guideSources,
  onPicked,
  disabled = false,
  className,
  children,
}: {
  channel: AdminTvSourceChannel;
  guideSources: readonly AdminTvGuideSource[];
  /** After a pick, or after a pick found the channel changed: read the list again. */
  onPicked: (written?: AdminTvSourceChannel) => void;
  /** While the list shows rows of another page or filter, still loading. */
  disabled?: boolean;
  className?: string;
  /** What the cell shows: the channel's guide as it is. */
  children: ReactNode;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  // Each opening is counted, so a pick that lands after the picker was
  // closed and opened again does not close the newer opening.
  const [opening, setOpening] = useState(0);
  const openings = useRef(0);
  const titleId = useId();
  const usable = guideSources.filter((source) => source.enabled);
  if (usable.length === 0) return <span className={className}>{children}</span>;
  return (
    <Popover
      open={open}
      onOpenChange={(next) => {
        if (next) {
          openings.current += 1;
          setOpening(openings.current);
        }
        setOpen(next);
      }}
    >
      <PopoverTrigger asChild>
        <button
          type="button"
          disabled={disabled}
          className={cn(
            "hover:bg-accent focus-visible:ring-ring -mx-1.5 block max-w-full rounded-md px-1.5 py-0.5 text-start focus-visible:ring-2 focus-visible:outline-none disabled:pointer-events-none max-lg:min-h-11",
            className,
          )}
        >
          <span className="block min-w-0">{children}</span>
          {!hasGuide(channel) && channel.guide.match !== "off" ? (
            <span aria-hidden="true" className="text-foreground block underline underline-offset-2">
              {t("web.admin.tv.live.suggest.choose")}
            </span>
          ) : null}
          {/* A block of its own: read after what the cell shows, apart from it. */}
          <span className="sr-only block">
            {t("web.admin.tv.live.suggest.open", { name: channel.name })}
          </span>
        </button>
      </PopoverTrigger>
      <PopoverContent
        aria-labelledby={titleId}
        className={cn(
          "bg-surface-raised w-[min(28rem,calc(100vw-2rem))] rounded-2xl p-4 shadow-xl",
          TOUCH_TARGETS,
        )}
        collisionPadding={16}
      >
        {open ? (
          <PickerBody
            channel={channel}
            guideSources={usable}
            titleId={titleId}
            onDone={(written) => {
              if (written && openings.current === opening) setOpen(false);
              onPicked(written);
            }}
          />
        ) : null}
      </PopoverContent>
    </Popover>
  );
}

function PickerBody({
  channel,
  guideSources,
  titleId,
  onDone,
}: {
  channel: AdminTvSourceChannel;
  guideSources: readonly AdminTvGuideSource[];
  titleId: string;
  /** With the channel as it was written, or without one when it has to be read again. */
  onDone: (written?: AdminTvSourceChannel) => void;
}) {
  const t = useT();
  const [error, setError] = useState("");
  const [typed, setTyped] = useState("");
  const query = useDebounce(typed.trim(), 250);
  const all = guideSources.length <= SEARCH_ALL_UP_TO;
  // One at a time, the search starts in the guide the channel already has.
  const own = channel.guide.guide_source_id;
  const [chosen, setChosen] = useState(() =>
    !all && own && guideSources.some((source) => source.id === own) ? own : lastGuide,
  );
  // Every guide, or the one chosen while it is still on.
  const one =
    guideSources.find((source) => source.id === chosen) ?? (all ? undefined : guideSources[0]);
  const guideSourceId = one?.id ?? ALL_GUIDES;
  const ids = (one ? [one] : guideSources).map((source) => source.id);
  const picking = useSingleFlight();
  const searchId = useId();
  const sourceName = (id: string) => guideSources.find((source) => source.id === id)?.name ?? id;

  const suggested = useGuideSuggestions(channel);
  const found = useInfiniteQuery({
    queryKey: ["admin", "tv", adminTvScope(), "live", "guideChannels", ids, query],
    // A page of every guide searched that has one more, as one list by name.
    queryFn: async ({ pageParam, signal }) => {
      const authority = captureAdminTvAuthority();
      const pages = await Promise.allSettled(
        Object.entries(pageParam).map(async ([id, cursor]) => ({
          id,
          ...(await listAdminTvGuideChannels(id, { q: query, cursor }, authority, signal)),
        })),
      );
      const read = pages.flatMap((page) => (page.status === "fulfilled" ? [page.value] : []));
      const failed = pages.find((page) => page.status === "rejected");
      if (failed && read.length === 0) throw failed.reason;
      const next = read.flatMap(({ id, nextCursor }) => (nextCursor ? [[id, nextCursor]] : []));
      return {
        offers: read
          .flatMap(({ id, items }) =>
            items.map(
              (item): GuideOffer => ({
                guideSourceId: id,
                key: item.key,
                label: item.display_names[0] ?? item.key,
              }),
            ),
          )
          .sort((a, b) => a.label.localeCompare(b.label, formatLocale(), { numeric: true })),
        next: next.length > 0 ? (Object.fromEntries(next) as Cursors) : undefined,
        partial: failed !== undefined,
      };
    },
    initialPageParam: Object.fromEntries(ids.map((id) => [id, undefined])) as Cursors,
    getNextPageParam: (last) => last.next,
    enabled: query !== "",
    staleTime: 60_000,
    retry: false,
  });

  const write = (body: AdminTvChannelGuideBody, said: string) =>
    picking.run(async () => {
      setError("");
      try {
        const written = await putAdminTvChannelGuide(
          { channel_id: channel.channel_id, etag: channel.etag },
          body,
        );
        toast.success(said);
        onDone(written);
      } catch (err) {
        if (isTvEditConflict(err)) {
          setError(t("web.admin.tv.live.suggest.changed"));
          onDone();
          return;
        }
        setError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });
  const pick = (offer: GuideOffer) =>
    write(
      { match: "override", guide_source_id: offer.guideSourceId, channel_key: offer.key },
      t("web.admin.tv.live.suggest.picked", { name: channel.name, guide: offer.label }),
    );

  const isCurrent = (offer: GuideOffer) =>
    hasGuide(channel) &&
    channel.guide.guide_source_id === offer.guideSourceId &&
    channel.guide.channel_key === offer.key;

  const offerButton = (offer: GuideOffer) => (
    <li key={`${offer.guideSourceId}\u0000${offer.key}`}>
      <button
        type="button"
        disabled={picking.pending}
        className={cn(
          ROW,
          "hover:bg-foreground/12 focus-visible:ring-ring min-h-12 focus-visible:ring-2 focus-visible:outline-none disabled:opacity-60",
        )}
        onClick={() => void pick(offer)}
      >
        <span className="min-w-0 flex-1">
          <span dir="auto" className="block truncate text-sm font-medium">
            {offer.label}
          </span>
          <span className="text-muted-foreground flex min-w-0 gap-x-2 text-xs">
            <span dir="ltr" className="truncate">
              {offer.key}
            </span>
            {guideSources.length > 1 ? (
              <span dir="auto" className="truncate">
                {sourceName(offer.guideSourceId)}
              </span>
            ) : null}
          </span>
        </span>
        {isCurrent(offer) ? (
          <Badge className="shrink-0">{t("web.admin.tv.live.suggest.current")}</Badge>
        ) : offer.reason ? (
          <Badge
            variant="secondary"
            className={cn(
              "bg-foreground/8 shrink-0",
              offer.reason !== "similar" && "bg-success/15 text-success-label",
            )}
          >
            {t(SUGGESTION_REASON[offer.reason])}
          </Badge>
        ) : null}
      </button>
    </li>
  );

  const searched = found.data?.pages.flatMap((page) => page.offers) ?? [];
  const searching = typed.trim() !== "";
  const waiting = <p className="text-muted-foreground py-2 text-sm">{t("common.loading")}</p>;

  return (
    <div className="space-y-4">
      <h3 id={titleId} className="text-base font-semibold" dir="auto">
        {t("web.admin.tv.live.suggest.title", { name: channel.name })}
      </h3>
      <div className="flex flex-wrap gap-2">
        <div className="relative min-w-40 flex-1">
          <Label htmlFor={searchId} className="sr-only">
            {t("web.admin.tv.live.mapping.search")}
          </Label>
          <Search
            className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 size-4 -translate-y-1/2"
            aria-hidden="true"
          />
          <Input
            id={searchId}
            className="ps-9"
            type="search"
            autoComplete="off"
            value={typed}
            placeholder={t("web.admin.tv.live.mapping.search")}
            onChange={(event) => setTyped(event.target.value)}
          />
        </div>
        {guideSources.length > 1 ? (
          <Select
            value={guideSourceId}
            onValueChange={(next) => {
              lastGuide = next;
              setChosen(next);
            }}
          >
            <SelectTrigger
              aria-label={t("web.admin.tv.live.mapping.source")}
              className="w-36 max-w-full"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent className={TOUCH_TARGETS}>
              {all ? (
                <SelectItem value={ALL_GUIDES}>
                  {t("web.admin.tv.live.suggest.allGuides")}
                </SelectItem>
              ) : null}
              {guideSources.map((source) => (
                <SelectItem key={source.id} value={source.id}>
                  {source.name}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : null}
      </div>
      {/* One list at a time: what a search finds takes the place of what is suggested. */}
      <section className="space-y-2" aria-live="polite">
        {searching ? (
          query === "" || found.isPending ? (
            waiting
          ) : found.isError ? (
            <p role="alert" className="text-destructive text-sm">
              {t("web.admin.tv.live.mapping.searchFailed")}
            </p>
          ) : (
            <>
              {searched.length === 0 ? (
                <p className="text-muted-foreground py-2 text-sm">
                  {t("web.admin.tv.live.mapping.noneFound")}
                </p>
              ) : (
                <ul className={LIST}>{searched.map(offerButton)}</ul>
              )}
              {found.data.pages.some((page) => page.partial) ? (
                <p role="alert" className="text-destructive text-sm">
                  {t("web.admin.tv.live.mapping.searchFailed")}
                </p>
              ) : null}
              {found.hasNextPage ? (
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  disabled={found.isFetchingNextPage}
                  onClick={() => void found.fetchNextPage()}
                >
                  {t("web.admin.tv.live.mapping.more")}
                </Button>
              ) : null}
            </>
          )
        ) : (
          <>
            <h4 className="text-muted-foreground text-xs font-medium">
              {t("web.admin.tv.live.suggest.heading")}
            </h4>
            {suggested.isError ? (
              <p role="alert" className="text-destructive text-sm">
                {t("web.admin.tv.live.suggest.loadFailed")}
              </p>
            ) : suggested.isPending ? (
              waiting
            ) : (
              <>
                {suggested.offers.length === 0 ? (
                  <p className="text-muted-foreground py-2 text-sm">
                    {t("web.admin.tv.live.suggest.none")}
                  </p>
                ) : (
                  <ul className={LIST}>{suggested.offers.map(offerButton)}</ul>
                )}
                {suggested.shared.map((s) => (
                  <div
                    key={`${s.guide_source_id}\u0000${s.channel_key}`}
                    className="bg-warning/10 flex items-start gap-2.5 rounded-xl px-3 py-2.5 text-sm"
                  >
                    <CircleAlert
                      className="text-warning-label mt-0.5 size-4 shrink-0"
                      aria-hidden="true"
                    />
                    <div className="min-w-0">
                      <p dir="auto" className="truncate font-medium">
                        {s.display_names[0] ?? s.channel_key}
                      </p>
                      <p dir="ltr" className="text-muted-foreground truncate text-xs">
                        {s.channel_key}
                      </p>
                      <p className="mt-1 text-xs">{t("web.admin.tv.live.suggest.sharedGuideId")}</p>
                    </div>
                  </div>
                ))}
                {suggested.partial ? (
                  <p className="text-muted-foreground text-xs">
                    {t("web.admin.tv.live.suggest.partial")}
                  </p>
                ) : null}
              </>
            )}
          </>
        )}
      </section>
      {error ? (
        <p role="alert" className="text-destructive text-sm">
          {error}
        </p>
      ) : null}
      <div className="border-foreground/10 space-y-2 border-t pt-3">
        <div className="flex flex-wrap gap-2">
          {/* Kept through every refresh, as a guide picked by hand is. */}
          {channel.guide.match !== "off" ? (
            <Button
              type="button"
              variant="secondary"
              size="sm"
              title={t("web.admin.tv.live.mapping.offHelp")}
              disabled={picking.pending}
              onClick={() => void write({ match: "off" }, t("web.admin.tv.live.channel.saved"))}
            >
              <CircleOff aria-hidden="true" />
              {t("web.admin.tv.live.mapping.off")}
            </Button>
          ) : null}
          {channel.guide.match === "off" || channel.guide.match === "override" ? (
            <Button
              type="button"
              variant="secondary"
              size="sm"
              title={t("web.admin.tv.live.mapping.autoHelp")}
              disabled={picking.pending}
              onClick={() => void write({ match: "auto" }, t("web.admin.tv.live.channel.saved"))}
            >
              <RotateCcw aria-hidden="true" />
              {t("web.admin.tv.live.mapping.auto")}
            </Button>
          ) : null}
        </div>
        <p className="text-muted-foreground text-xs">{t("web.admin.tv.live.mapping.timing")}</p>
      </div>
    </div>
  );
}
