import type { MouseEvent as ReactMouseEvent, ReactNode, RefObject } from "react";
import { useCallback, useEffect, useId, useMemo, useRef, useState } from "react";
import { Link } from "react-router";
import { useLivePlaybackPosition } from "@/hooks/admin/useLivePlaybackPosition";
import { AdminSessionActions } from "@/components/AdminSessionActions";
import { JellyfinSessionPill } from "@/components/JellyfinSessionPill";
import { PlaybackRouteBadges } from "@/components/PlaybackRouteBadges";
import { SiloDirectBadge } from "@/components/SiloDirectBadge";
import { useRealtimeEvents } from "@/components/realtimeEventsContext";
import { useOperationalLogs } from "@/hooks/queries/admin/logs";
import { usePageActivity } from "@/hooks/usePageActivity";
import { Input } from "@/components/ui/input";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuCheckboxItem,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import type { AdminSession, OperationalLogEntry, IPUserEntry } from "@/api/types";
import { useIPUsers } from "@/hooks/queries/admin/ips";
import { useAdminSessions } from "@/hooks/queries/admin/stats";
import {
  activityMethodMeta,
  classifyActivityMethod,
  compareActivityMethods,
  decisionBadgeClass,
  formatAudioSummary,
  formatDecisionLabel,
  formatDeliveredAudioSummary,
  formatDeliveredContainerSummary,
  formatDeliveredVideoSummary,
  formatPlaybackPosition,
  formatRequestedSourceSwitch,
  formatSessionBitrate,
  formatSourceContainerSummary,
  formatToneMapSummary,
  formatTranscodeModeSummary,
  formatVideoSummary,
  getAudioConversion,
  getPlaybackProgress,
  getPlaybackSessionSubtitle,
  getSessionBitrate,
  getSessionClientLabel,
  getSessionClientLabelFull,
  getSessionRouteNodes,
  getVideoConversion,
  isEpisodeSession,
  isSiloDirectSession,
  normalizeContainerDecision,
  normalizeStreamDecision,
  showsSessionRoutes,
  summarizeActivity,
  type ActivityRouteNode,
  type StreamConversion,
} from "@/pages/adminActivityPresentation";
import { getAdaptationReasons, type AdaptationReason } from "@/pages/adminActivityReasons";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import {
  AudioLines,
  ChevronDown,
  ChevronRight,
  Clock,
  FileText,
  Film,
  Filter,
  Gauge,
  Globe,
  LayoutGrid,
  Pause,
  Play,
  Rows3,
  Search,
  Terminal,
  X,
} from "lucide-react";
import { formatDateTime, formatTime } from "@/lib/datetime";
import { formatLocale, joinList } from "@/lib/appLocale";
import { englishText, numberText, type TextValues, type Translate, useT } from "@/i18n";
import type { MessageKey } from "@/locales/keys";
import { InsightSectionError } from "./insightsShared";

type SortField = "username" | "media" | "method" | "bitrate" | "node" | "started";
type SortDir = "asc" | "desc";
type ActivityView = "table" | "cards";

const NO_SESSIONS: AdminSession[] = [];

const MIDDLE_DOT = "·";
const SORT_ASC_MARK = "▲";
const SORT_DESC_MARK = "▼";

/**
 * Links inside a row that itself toggles details, underlined on hover like the
 * other admin tables while the row's highlight steps back (ROW_HOVER_CLASS).
 * The default theme's primary matches its foreground, so the color alone
 * shows nothing there.
 */
const ROW_LINK_CLASS =
  "rounded-sm decoration-1 underline-offset-3 transition-colors hover:text-primary hover:underline active:underline focus-visible:text-primary focus-visible:underline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring";
/**
 * A row link's text, truncated with "…" inside the link. The link itself can't
 * truncate: Firefox and WebKit clip its text to its rounded corners with either
 * `overflow: hidden` or `overflow-x: clip`, which cuts off a first or last
 * letter's descender (the "j" in "jordan"). This box has no corners, and the
 * link keeps its rounded focus ring. It clips only the inline axis: `truncate`'s
 * `overflow: hidden` would cut the top of "Ẩ" and Arabic vowel marks below the
 * line. Padding offset by a negative margin, as in `OVERFLOW_CLIP`, moves the clip
 * past the text's edges, so ink that reaches beyond them (the hook of a leading
 * "j") stays whole. The box takes no pointer events, so its padding can't catch
 * a click meant for a neighbouring link or the row; the link's own box still
 * does. A flex-item link needs `min-w-0` to shrink; a block link needs
 * `flow-root`, or the negative margins pass through it and stretch its focus
 * ring.
 */
function RowLinkText({ children, className = "" }: { children: ReactNode; className?: string }) {
  return (
    <span
      className={`pointer-events-none -m-[0.25em] block overflow-x-clip p-[0.25em] text-ellipsis whitespace-nowrap ${className}`}
    >
      {children}
    </span>
  );
}
/**
 * A clickable row's highlight and lit expand chevron, held back while the
 * pointer is on a link or a button that does something else; the expand
 * controls keep them. Uses the app's pointer-gated hover variant.
 */
const ROW_HOVER_CLASS =
  "transition-colors hover:[&:not(:has(a:hover,button:not([data-row-toggle]):hover))]:bg-surface-hover hover:[&:not(:has(a:hover,button:not([data-row-toggle]):hover))_[data-row-chevron]]:text-foreground";

/**
 * The stream table's two layouts. Rows and the header share one column
 * template; the route column only exists when a route is worth showing
 * (see showsSessionRoutes). Below the container width the columns need, rows
 * become stacked cards. Widths are in rem so larger fonts stack sooner.
 *
 * Every track has the same width in the header and in each row, because they
 * are separate grids: the last track fits a row's two 1.75rem action buttons
 * and their 0.125rem gap. An `auto` track there would be empty in the header,
 * give the flexible columns more room, and push the header labels right of
 * their values.
 */
interface TableLayout {
  columns: string;
  /** Classes that show an element only in the table layout. */
  table: string;
  /** Classes that show an element only in the stacked layout. */
  stacked: string;
  /** Classes that put a row's details in three columns in the table layout. */
  panel: string;
  /** Classes that rule off the second and third details columns. */
  panelColumn: string;
  /**
   * Classes for the rows' container. In the table layout a control focused
   * while under the pinned header (Shift+Tab back up the table) scrolls to
   * 4rem, clear of the header and of the shell's activity control beside it.
   * `[data-row-scroller]` marks boxes that scroll on their own, which
   * Chromium and Firefox let the keyboard focus. A root scroll-padding would
   * also scroll the page when the header's own buttons take focus.
   */
  rows: string;
}

const TABLE_LAYOUT: TableLayout = {
  columns:
    "grid-cols-[1.75rem_minmax(13rem,1.5fr)_minmax(9.5rem,1fr)_minmax(14rem,1.6fr)_minmax(7rem,1fr)_4.5rem_3.625rem]",
  table: "hidden @min-[62rem]:grid",
  stacked: "@min-[62rem]:hidden",
  panel: "@min-[62rem]:grid-cols-[minmax(0,1.7fr)_minmax(0,1fr)_minmax(0,1fr)]",
  panelColumn: "@min-[62rem]:border-border/40 @min-[62rem]:border-s @min-[62rem]:ps-5",
  rows: "@min-[62rem]:[&_:is(a,button,[tabindex],[data-row-scroller])]:scroll-mt-16",
};

const TABLE_LAYOUT_WITH_ROUTE: TableLayout = {
  columns:
    "grid-cols-[1.75rem_minmax(13rem,1.5fr)_minmax(9.5rem,1fr)_minmax(14rem,1.6fr)_minmax(7rem,1fr)_minmax(7rem,1fr)_4.5rem_3.625rem]",
  table: "hidden @min-[70rem]:grid",
  stacked: "@min-[70rem]:hidden",
  panel: "@min-[70rem]:grid-cols-[minmax(0,1.7fr)_minmax(0,1fr)_minmax(0,1fr)]",
  panelColumn: "@min-[70rem]:border-border/40 @min-[70rem]:border-s @min-[70rem]:ps-5",
  rows: "@min-[70rem]:[&_:is(a,button,[tabindex],[data-row-scroller])]:scroll-mt-16",
};

const STACKED_SORT_FIELDS: [SortField, MessageKey][] = [
  ["username", "web.admin.activity.column.user"],
  ["media", "web.admin.activity.column.stream"],
  ["method", "web.admin.activity.column.playback"],
  ["bitrate", "web.admin.activity.column.bitrate"],
  ["node", "web.admin.activity.column.route"],
  ["started", "web.admin.activity.column.time"],
];

/** The admin's last chosen layout, kept per browser. */
const VIEW_STORAGE_KEY = "silo.admin.activity.view";
/**
 * Until the admin picks a layout, a handful of streams opens as cards, which
 * read at a glance, and more opens as the table, which scans faster. The
 * choice is made from the first loaded list each time the tab opens, so the
 * layout doesn't flip as streams start and stop while it's open.
 */
const AUTO_CARDS_MAX_STREAMS = 8;

function readStoredView(): ActivityView | null {
  try {
    const value = localStorage.getItem(VIEW_STORAGE_KEY);
    return value === "table" || value === "cards" ? value : null;
  } catch {
    return null;
  }
}

function storeView(view: ActivityView) {
  try {
    localStorage.setItem(VIEW_STORAGE_KEY, view);
  } catch {
    // Storage is unavailable; the choice lasts until the page closes.
  }
}

// Filter controls: a segmented group per filter, so one choice per group reads
// as one control instead of a run of loose chips. The 1px gap shows the group's
// border color between segments, which keeps the dividers right when a narrow
// screen wraps a group onto two lines. The active segment's tint sits over it.
const SEGMENTED_GROUP_CLASS =
  "border-border bg-border inline-flex max-w-full flex-wrap gap-px overflow-hidden rounded-md border";

function segmentClass(active: boolean): string {
  return `focus-visible:ring-ring inline-flex h-7.5 grow items-center justify-center gap-1.5 px-2.5 text-[0.75rem] font-medium whitespace-nowrap transition-colors focus-visible:ring-2 focus-visible:outline-none focus-visible:ring-inset ${
    active
      ? "bg-primary/10 text-foreground"
      : "bg-surface text-muted-foreground hover:bg-secondary hover:text-foreground"
  }`;
}

/** The chevron button that shows a row's or card's details. */
const DETAILS_BUTTON_CLASS =
  "text-muted-foreground hover:text-foreground hover:bg-surface-raised flex h-7 w-7 shrink-0 items-center justify-center rounded-md transition-colors";

const NODE_KIND_ORDER: ActivityRouteNode["kind"][] = ["proxy", "transcode", "server", "legacy"];

/**
 * The node filter is a menu, not a chip per node: the list grows with the
 * cluster, and a row of chips would wrap the toolbar on a large deployment.
 */
function NodeFilterMenu({
  nodes,
  selected,
  onSelect,
}: {
  nodes: (ActivityRouteNode & { count: number })[];
  selected: string | null;
  onSelect: (key: string | null) => void;
}) {
  const t = useT();
  const selectedNode = nodes.find((node) => node.key === selected);
  const groups = NODE_KIND_ORDER.map((kind) =>
    nodes.filter((node) => node.kind === kind).sort((a, b) => b.count - a.count),
  ).filter((group) => group.length > 0);

  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        className={`focus-visible:ring-ring inline-flex h-8 max-w-full items-center gap-1.5 rounded-md border px-2.5 text-[0.75rem] font-medium whitespace-nowrap transition-colors focus-visible:ring-2 focus-visible:outline-none ${
          selectedNode
            ? "border-primary/40 bg-primary/10 text-foreground"
            : "border-border bg-surface text-muted-foreground hover:text-foreground"
        }`}
      >
        {selectedNode ? (
          <>
            <span className="text-muted-foreground">{selectedNode.label}</span>
            <span dir="auto" className="truncate">
              {selectedNode.name}
            </span>
          </>
        ) : (
          t("web.admin.activity.route.node")
        )}
        <ChevronDown className="h-3.5 w-3.5 opacity-60" aria-hidden="true" />
      </DropdownMenuTrigger>
      <DropdownMenuContent
        align="start"
        // The cap and the padding keep a long node name's menu inside the screen with even
        // margins, so the name is cut instead of pushing the menu past the edge.
        collisionPadding={16}
        aria-label={t("web.admin.activity.summary.byNode")}
        className="max-w-[calc(100vw-2rem)] min-w-56"
      >
        {groups.map((group, index) => (
          <div key={group[0]!.kind} role="group" aria-label={group[0]!.label}>
            {index > 0 && <DropdownMenuSeparator />}
            <DropdownMenuLabel className="text-muted-foreground text-[0.6875rem] font-medium">
              {group[0]!.label}
            </DropdownMenuLabel>
            {group.map((node) => (
              <DropdownMenuCheckboxItem
                key={node.key}
                checked={node.key === selected}
                onCheckedChange={(checked) => onSelect(checked ? node.key : null)}
                className="text-[0.8125rem]"
              >
                <span dir="auto" className="truncate">
                  {node.name}
                </span>
                <span className="text-muted-foreground ms-auto ps-4 tabular-nums">
                  {numberText(node.count)}
                </span>
              </DropdownMenuCheckboxItem>
            ))}
          </div>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

// Sort keys and search compare English text (and the shown text, for search),
// so a language change neither reorders rows nor loses a typed English query.
function routeSortValue(session: AdminSession): string {
  return getSessionRouteNodes(session, englishText)
    .map((node) => `${node.label} ${node.name}`)
    .join(" ");
}

/**
 * The Insights page's live tab: every playback session streaming now. The page
 * header's Refresh button re-reads the sessions on this tab.
 */
export function LiveActivityTab() {
  const t = useT();
  const {
    data: loadedSessions,
    isLoading,
    error: sessionsError,
    refetch: refresh,
  } = useAdminSessions();
  const sessions = loadedSessions ?? NO_SESSIONS;
  const { connectionState } = useRealtimeEvents();
  const pageActivity = usePageActivity();
  const wasRealtimePausedRef = useRef(!pageActivity.canApplyRealtimeUpdates);
  const [storedView, setStoredView] = useState<ActivityView | null>(readStoredView);
  const [autoView, setAutoView] = useState<ActivityView | null>(null);
  // Only a loaded list counts: a failed or not-yet-started load has no streams
  // to count, and deciding from it would fix the layout before any arrive.
  if (autoView === null && loadedSessions !== undefined) {
    setAutoView(sessions.length > AUTO_CARDS_MAX_STREAMS ? "table" : "cards");
  }
  const view: ActivityView = storedView ?? autoView ?? "table";
  const chooseView = useCallback((next: ActivityView) => {
    storeView(next);
    setStoredView(next);
  }, []);
  const [detailsSessionId, setDetailsSessionId] = useState<string | null>(null);
  // The control that opened a card's details, which takes focus back when they close.
  const detailsReturnFocusRef = useRef<HTMLElement | null>(null);
  const [search, setSearch] = useState("");
  const [methodFilter, setMethodFilter] = useState<string | null>(null);
  const [nodeFilter, setNodeFilter] = useState<string | null>(null);
  const [typeFilter, setTypeFilter] = useState<string | null>(null);
  const [siloDirectOnly, setSiloDirectOnly] = useState(false);
  const [sortField, setSortField] = useState<SortField>("started");
  const [sortDir, setSortDir] = useState<SortDir>("desc");
  const [ipLookupOpen, setIPLookupOpen] = useState(false);
  const [ipLookupSeed, setIPLookupSeed] = useState("");

  // Realtime updates pause while the page is hidden; catch up when it returns.
  useEffect(() => {
    if (!pageActivity.canApplyRealtimeUpdates) {
      wasRealtimePausedRef.current = true;
      return;
    }
    if (!wasRealtimePausedRef.current) {
      return;
    }

    wasRealtimePausedRef.current = false;
    void refresh();
  }, [pageActivity.canApplyRealtimeUpdates, refresh]);

  // Aggregate counts
  const methods = useMemo(() => {
    const counts: Record<string, number> = {};
    for (const s of sessions) {
      const method = classifyActivityMethod(s);
      counts[method] = (counts[method] || 0) + 1;
    }
    return counts;
  }, [sessions]);

  const routeNodes = useMemo(() => {
    const counts = new Map<string, ActivityRouteNode & { count: number }>();
    for (const session of sessions) {
      for (const node of getSessionRouteNodes(session)) {
        const current = counts.get(node.key);
        counts.set(node.key, {
          ...node,
          count: (current?.count ?? 0) + 1,
        });
      }
    }
    return [...counts.values()];
    // Node labels come from t() inside getSessionRouteNodes.
    // eslint-disable-next-line react-hooks/exhaustive-deps -- rebuild on a language change
  }, [sessions, t]);

  const totals = useMemo(() => summarizeActivity(sessions), [sessions]);
  const siloDirectCount = useMemo(() => sessions.filter(isSiloDirectSession).length, [sessions]);
  const layout = useMemo(
    () => (showsSessionRoutes(sessions) ? TABLE_LAYOUT_WITH_ROUTE : TABLE_LAYOUT),
    [sessions],
  );
  const showRoute = layout === TABLE_LAYOUT_WITH_ROUTE;

  // Filter + sort
  const filtered = useMemo(() => {
    let result = sessions;
    if (search) {
      const q = search.toLowerCase();
      result = result.filter(
        (s) =>
          s.username?.toLowerCase().includes(q) ||
          s.profile_name?.toLowerCase().includes(q) ||
          s.media_title?.toLowerCase().includes(q) ||
          s.series_title?.toLowerCase().includes(q) ||
          // The label the row shows ("1.3.0 (31)") and the exact one, which
          // adds the channel and answers "build 31".
          getSessionClientLabel(s).toLowerCase().includes(q) ||
          getSessionClientLabelFull(s).toLowerCase().includes(q) ||
          s.client_user_agent?.toLowerCase().includes(q) ||
          s.client_ip?.toLowerCase().includes(q) ||
          [...getSessionRouteNodes(s), ...getSessionRouteNodes(s, englishText)].some((node) =>
            `${node.label} ${node.name}`.toLowerCase().includes(q),
          ),
      );
    }
    if (methodFilter) result = result.filter((s) => classifyActivityMethod(s) === methodFilter);
    if (nodeFilter) {
      result = result.filter((s) =>
        getSessionRouteNodes(s).some((node) => node.key === nodeFilter),
      );
    }
    if (siloDirectOnly) result = result.filter(isSiloDirectSession);
    if (typeFilter) {
      // A file linked to a show with no matching episode row is reported as
      // the show itself, so the episode choice keeps both.
      result = result.filter((s) =>
        typeFilter === "episode"
          ? s.media_type === "episode" || s.media_type === "series"
          : s.media_type === typeFilter,
      );
    }

    return [...result].sort((a, b) => {
      let cmp = 0;
      switch (sortField) {
        case "username":
          cmp = (a.username || "").localeCompare(b.username || "");
          break;
        case "media":
          cmp = getDisplayTitle(a, englishText).localeCompare(getDisplayTitle(b, englishText));
          break;
        case "method":
          cmp = compareActivityMethods(classifyActivityMethod(a), classifyActivityMethod(b));
          break;
        case "bitrate":
          cmp = (a.stream_bitrate_kbps ?? 0) - (b.stream_bitrate_kbps ?? 0);
          break;
        case "node":
          cmp = routeSortValue(a).localeCompare(routeSortValue(b));
          break;
        case "started":
          cmp = new Date(a.started_at).getTime() - new Date(b.started_at).getTime();
          break;
      }
      return sortDir === "asc" ? cmp : -cmp;
    });
    // Search also matches the shown route text, which comes from t() inside
    // getSessionRouteNodes.
    // eslint-disable-next-line react-hooks/exhaustive-deps -- re-filter on a language change
  }, [
    sessions,
    search,
    methodFilter,
    nodeFilter,
    typeFilter,
    siloDirectOnly,
    sortField,
    sortDir,
    t,
  ]);

  const toggleSort = (field: SortField) => {
    if (sortField === field) {
      setSortDir((d) => (d === "asc" ? "desc" : "asc"));
    } else {
      setSortField(field);
      setSortDir(field === "started" || field === "bitrate" ? "desc" : "asc");
    }
  };

  const activeFilters = [methodFilter, nodeFilter, typeFilter, siloDirectOnly].filter(
    Boolean,
  ).length;

  const runIPLookup = useCallback((ip: string) => {
    const trimmed = ip.trim();
    if (!trimmed) {
      return;
    }
    setIPLookupSeed(trimmed);
    setIPLookupOpen(true);
  }, []);

  // Sessions that end while their details are open close the panel, and
  // forget it, so the same session showing up again doesn't reopen it.
  const detailsSession = detailsSessionId
    ? sessions.find((session) => session.session_id === detailsSessionId)
    : undefined;
  if (detailsSessionId !== null && loadedSessions !== undefined && !detailsSession) {
    setDetailsSessionId(null);
  }

  if (isLoading)
    return <div className="text-muted-foreground pb-8">{t("web.admin.activity.page.loading")}</div>;
  // A failed load has no list to show; an empty one would read as "nothing is playing".
  // The toolbar stays, since IP lookup doesn't need the list.
  const loadFailed = loadedSessions === undefined && sessionsError !== null;

  const summary =
    sessions.length === 0
      ? t("web.admin.activity.page.noStreams")
      : [
          t("web.admin.activity.page.subtitle", {
            count: sessions.length,
            count_text: sessions.length,
            nodes: routeNodes.length,
            nodes_text: routeNodes.length,
          }),
          totals.videoTranscodes > 0 &&
            t("web.admin.activity.summary.videoTranscodes", {
              count: totals.videoTranscodes,
              count_text: totals.videoTranscodes,
            }),
          totals.bitrateKbps > 0 &&
            t("web.admin.activity.summary.bandwidth", {
              rate: formatSessionBitrate(totals.bitrateKbps) ?? "",
            }),
          totals.remote > 0 &&
            t("web.admin.activity.summary.remote", { count_text: totals.remote }),
          totals.paused > 0 &&
            t("web.admin.activity.summary.paused", { count_text: totals.paused }),
        ]
          .filter(Boolean)
          .join(` ${MIDDLE_DOT} `);

  return (
    <div className="space-y-4">
      {/* Search, filters, and layout, where the other tabs keep their date and filter bar */}
      <div className="surface-panel flex flex-wrap items-center gap-2.5 rounded-2xl border-0 p-3">
        <div className="relative w-full sm:w-80">
          <Search className="text-muted-foreground pointer-events-none absolute start-3 top-1/2 h-3.5 w-3.5 -translate-y-1/2" />
          <Input
            placeholder={t("web.admin.activity.filter.placeholder")}
            aria-label={t("web.admin.activity.filter.placeholder")}
            value={search}
            onChange={(e) => setSearch(e.target.value)}
            className="h-8 ps-9 pe-8 text-[0.8125rem]"
          />
          {search && (
            <button
              type="button"
              onClick={() => setSearch("")}
              aria-label={t("web.admin.users.list.clearSearch")}
              className="text-muted-foreground hover:text-foreground absolute end-2.5 top-1/2 -translate-y-1/2"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          )}
        </div>
        {sessions.length > 0 && (
          <div
            role="group"
            aria-label={t("web.admin.activity.summary.methodHeading")}
            className={SEGMENTED_GROUP_CLASS}
          >
            {Object.entries(methods)
              .sort(([a], [b]) => compareActivityMethods(a, b))
              .map(([method, count]) => {
                const meta = activityMethodMeta(method);
                return (
                  <button
                    key={method}
                    type="button"
                    title={meta.description}
                    aria-label={t("web.admin.activity.summary.methodFilter", {
                      method: meta.label,
                      count: count,
                    })}
                    aria-pressed={methodFilter === method}
                    onClick={() => setMethodFilter(methodFilter === method ? null : method)}
                    className={segmentClass(methodFilter === method)}
                  >
                    <span
                      aria-hidden="true"
                      className={`inline-block h-2 w-2 rounded-full ${meta.swatchClass}`}
                    />
                    {meta.label}
                    <span className="text-muted-foreground tabular-nums">{numberText(count)}</span>
                  </button>
                );
              })}
          </div>
        )}
        <div className={SEGMENTED_GROUP_CLASS}>
          {(["movie", "episode"] as const).map((type) => (
            <button
              key={type}
              type="button"
              aria-pressed={typeFilter === type}
              onClick={() => setTypeFilter(typeFilter === type ? null : type)}
              className={segmentClass(typeFilter === type)}
            >
              {type === "movie"
                ? t("web.admin.activity.filter.movies")
                : t("web.admin.activity.filter.series")}
            </button>
          ))}
        </div>
        {/* Stays while it is on, so the last Silo Direct stream ending doesn't
            leave a filter with no button. */}
        {(siloDirectCount > 0 || siloDirectOnly) && (
          <div className={SEGMENTED_GROUP_CLASS}>
            <button
              type="button"
              title={t("web.player.routeBadge.siloDirectTitle")}
              aria-pressed={siloDirectOnly}
              onClick={() => setSiloDirectOnly((only) => !only)}
              className={segmentClass(siloDirectOnly)}
            >
              {t("web.player.routeBadge.siloDirect")}
              <span className="text-muted-foreground tabular-nums">
                {numberText(siloDirectCount)}
              </span>
            </button>
          </div>
        )}
        {routeNodes.length > 1 && (
          <NodeFilterMenu nodes={routeNodes} selected={nodeFilter} onSelect={setNodeFilter} />
        )}
        {activeFilters > 0 && (
          <button
            type="button"
            onClick={() => {
              setMethodFilter(null);
              setNodeFilter(null);
              setTypeFilter(null);
              setSiloDirectOnly(false);
            }}
            className="text-muted-foreground hover:text-foreground flex items-center gap-1 text-[0.75rem]"
          >
            <X className="h-3 w-3" />
            {t("web.admin.activity.filter.clear")}
          </button>
        )}
        <div className="ms-auto flex flex-wrap items-center gap-2">
          <RealtimeStatus state={connectionState} />
          <ViewToggle view={view} onChange={chooseView} />
          <Button
            variant="outline"
            size="sm"
            onClick={() => {
              setIPLookupSeed("");
              setIPLookupOpen(true);
            }}
          >
            <Globe className="h-3.5 w-3.5" />
            {t("web.admin.activity.ipLookup.heading")}
          </Button>
        </div>
      </div>

      {loadFailed ? null : (
        <div className="text-muted-foreground space-y-1 text-[0.8125rem]">
          <p>{summary}</p>
          {(search || activeFilters > 0) && (
            <p className="text-[0.75rem]">
              {t("web.admin.activity.filter.showing", {
                total: sessions.length,
                shown: filtered.length,
                total_text: sessions.length,
              })}
            </p>
          )}
        </div>
      )}

      {loadFailed ? (
        <InsightSectionError
          error={sessionsError}
          onRetry={() => {
            void refresh();
          }}
        />
      ) : filtered.length === 0 ? (
        <EmptyState hasData={sessions.length > 0} />
      ) : view === "cards" ? (
        <div className="space-y-3">
          <SortBar
            showRoute={showRoute}
            current={sortField}
            dir={sortDir}
            onSort={toggleSort}
            className="px-1"
          />
          <div className="grid grid-cols-[repeat(auto-fill,minmax(min(100%,21rem),1fr))] gap-3">
            {filtered.map((session) => (
              <StreamCard
                key={session.session_id}
                session={session}
                showRoute={showRoute}
                onIPLookup={runIPLookup}
                onOpenDetails={(returnFocusTo) => {
                  detailsReturnFocusRef.current = returnFocusTo;
                  setDetailsSessionId(session.session_id);
                }}
              />
            ))}
          </div>
        </div>
      ) : (
        <div className="bg-card border-border @container overflow-clip rounded-lg border">
          {/* Sort controls for the stacked rows, which have no column headers */}
          <SortBar
            showRoute={showRoute}
            current={sortField}
            dir={sortDir}
            onSort={toggleSort}
            className={`border-border bg-surface/50 border-b px-4 py-2.5 ${layout.stacked}`}
          />

          {/* Table header, which stays in view while the page scrolls, below any
              impersonation banner */}
          <div
            className={`border-border bg-card/95 sticky top-(--impersonation-banner-height) z-10 ${layout.table} ${layout.columns} items-center gap-3 border-b px-3 py-2 backdrop-blur`}
          >
            <span />
            <SortHeader field="media" current={sortField} dir={sortDir} onClick={toggleSort}>
              {t("web.admin.activity.column.stream")}
            </SortHeader>
            <SortHeader field="username" current={sortField} dir={sortDir} onClick={toggleSort}>
              {t("web.admin.activity.column.user")}
            </SortHeader>
            <SortHeader field="method" current={sortField} dir={sortDir} onClick={toggleSort}>
              {t("web.admin.activity.column.playback")}
            </SortHeader>
            <SortHeader field="bitrate" current={sortField} dir={sortDir} onClick={toggleSort}>
              {t("web.admin.activity.column.bitrate")}
            </SortHeader>
            {showRoute && (
              <SortHeader field="node" current={sortField} dir={sortDir} onClick={toggleSort}>
                {t("web.admin.activity.column.route")}
              </SortHeader>
            )}
            <SortHeader
              field="started"
              current={sortField}
              dir={sortDir}
              onClick={toggleSort}
              className="justify-end"
            >
              {t("web.admin.activity.column.time")}
            </SortHeader>
            <span className="sr-only">{t("web.admin.activity.column.actions")}</span>
          </div>

          {/* Rows */}
          <div className={layout.rows}>
            {filtered.map((session) => (
              <StreamRow
                key={session.session_id}
                session={session}
                layout={layout}
                showRoute={showRoute}
                onIPLookup={runIPLookup}
              />
            ))}
          </div>
        </div>
      )}

      <StreamDetailsSheet
        session={detailsSession}
        onClose={() => setDetailsSessionId(null)}
        returnFocusRef={detailsReturnFocusRef}
        onIPLookup={runIPLookup}
      />
      <IPLookupDialog open={ipLookupOpen} onOpenChange={setIPLookupOpen} seed={ipLookupSeed} />
    </div>
  );
}

// --- Sub-components ---

/** One quiet status line; it only draws attention when updates aren't live. */
function RealtimeStatus({ state }: { state: "connecting" | "live" | "disconnected" }) {
  const t = useT();
  return (
    <span
      role="status"
      title={t("web.admin.activity.realtime.heading")}
      className={`inline-flex items-center gap-1.5 px-1 text-[0.75rem] ${
        state === "live" ? "text-muted-foreground" : "text-warning font-medium"
      }`}
    >
      <span
        aria-hidden="true"
        className={`h-1.5 w-1.5 rounded-full ${
          state === "live" ? "bg-success" : state === "connecting" ? "bg-warning" : "bg-destructive"
        }`}
      />
      {formatConnectionState(state, t)}
    </span>
  );
}

function StreamRow({
  session,
  layout,
  showRoute,
  onIPLookup,
}: {
  session: AdminSession;
  layout: TableLayout;
  showRoute: boolean;
  onIPLookup: (ip: string) => void;
}) {
  const t = useT();
  const panelId = useId();
  const username =
    session.username || t("web.admin.activity.userFallback", { id: session.user_id });
  const [detailsOpen, setDetailsOpen] = useState(false);
  const [ffmpegOpen, setFFmpegOpen] = useState(false);
  const ffmpegLogsHref = sessionFFmpegLogsHref(session);
  const ffmpegLogs = useOperationalLogs(
    {
      playback_session_id: session.session_id,
      component: "ffmpeg",
      limit: 12,
    },
    ffmpegOpen,
  );
  const ffmpegRows = ffmpegLogs.data?.entries ?? [];
  const expandedOpen = detailsOpen || ffmpegOpen;
  const reasons = getAdaptationReasons(session);
  const activityMethod = classifyActivityMethod(session);

  const toggleDetails = () => {
    setDetailsOpen((open) => {
      const nextOpen = !open;
      if (!nextOpen) {
        setFFmpegOpen(false);
      }
      return nextOpen;
    });
  };
  const openDetails = () => setDetailsOpen(true);
  // A click anywhere on the row toggles its details, as a mouse shortcut for
  // the expand button (which stays the keyboard and screen-reader control).
  const onRowClick = (event: ReactMouseEvent<HTMLElement>) => {
    if (isPlainSurfaceClick(event)) toggleDetails();
  };
  const toggleFFmpeg = () => {
    setFFmpegOpen((open) => {
      const nextOpen = !open;
      if (nextOpen) {
        setDetailsOpen(true);
      }
      return nextOpen;
    });
  };

  const actions = <SessionActions session={session} />;
  const expandButton = (
    <button
      type="button"
      data-row-toggle
      onClick={toggleDetails}
      aria-expanded={expandedOpen}
      aria-controls={expandedOpen ? panelId : undefined}
      aria-label={t("web.admin.activity.row.details")}
      title={t("web.admin.activity.row.details")}
      className={DETAILS_BUTTON_CLASS}
    >
      <ChevronRight
        aria-hidden="true"
        data-row-chevron
        className={`h-4 w-4 transition-[transform,color] rtl:-scale-x-100 ${expandedOpen ? "rotate-90 rtl:-rotate-90" : ""}`}
      />
    </button>
  );

  return (
    <div className="border-border/40 border-b last:border-b-0">
      {/* Table row */}
      <div
        onClick={onRowClick}
        className={`${layout.table} ${layout.columns} ${ROW_HOVER_CLASS} cursor-pointer items-center gap-3 px-3 py-2`}
      >
        {expandButton}
        <MediaCell session={session} />
        <ViewerCell session={session} onIPLookup={onIPLookup} />
        <div className="min-w-0 space-y-0.5">
          <MethodLine
            method={activityMethod}
            badge={
              showRoute ? null : (
                <SiloDirectBadge session={session} className={METHOD_LINE_BADGE_CLASS} />
              )
            }
            reasons={reasons}
            expanded={expandedOpen}
            panelId={panelId}
            onMore={openDetails}
          />
          <ConversionLine kind="video" session={session} />
          <ConversionLine kind="audio" session={session} />
        </div>
        <BitrateCell session={session} />
        {showRoute && (
          <div className="flex min-w-0 flex-wrap gap-1">
            <PlaybackRouteBadges session={session} showLocation={false} />
          </div>
        )}
        <SessionCell session={session} />
        <div className="flex items-center justify-end gap-0.5">
          <Button
            variant="ghost"
            size="icon"
            className="h-7 w-7"
            onClick={toggleFFmpeg}
            aria-label={
              ffmpegOpen
                ? t("web.admin.activity.row.hideFfmpeg")
                : t("web.admin.activity.row.ffmpeg")
            }
            title={
              ffmpegOpen
                ? t("web.admin.activity.row.hideFfmpeg")
                : t("web.admin.activity.row.ffmpeg")
            }
          >
            <Terminal className="h-3.5 w-3.5" />
          </Button>
          {actions}
        </div>
      </div>

      {/* Stacked card */}
      <div
        onClick={onRowClick}
        className={`${layout.stacked} ${ROW_HOVER_CLASS} flex cursor-pointer gap-3 px-3 py-3`}
      >
        <Poster session={session} size="stacked" />
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex items-start gap-2">
            <div className="min-w-0 flex-1">
              <TitleLink session={session} />
              {isEpisodeSession(session) ? (
                // The episode code and title, under the show's title.
                <div className="text-muted-foreground truncate text-[0.75rem]">
                  {getPlaybackSessionSubtitle(session)}
                </div>
              ) : null}
              <div className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-[0.75rem]">
                <Link
                  to={`/admin/users/${session.user_id}`}
                  title={username}
                  dir="auto"
                  className={`${ROW_LINK_CLASS} min-w-0`}
                >
                  <RowLinkText>{username}</RowLinkText>
                </Link>
                <ProfilePill session={session} />
                <JellyfinSessionPill session={session} />
                {getSessionClientLabel(session) ? (
                  <>
                    <span aria-hidden="true" className="shrink-0">
                      {MIDDLE_DOT}
                    </span>
                    <span dir="auto" className="truncate">
                      {getSessionClientLabel(session)}
                    </span>
                  </>
                ) : null}
              </div>
            </div>
            <div className="-me-1 shrink-0">{actions}</div>
          </div>
          <div className="flex items-center gap-1">
            <div className="min-w-0 flex-1">
              <MethodLine
                method={activityMethod}
                badge={<SiloDirectBadge session={session} className={METHOD_LINE_BADGE_CLASS} />}
                reasons={reasons}
                expanded={expandedOpen}
                panelId={panelId}
                onMore={openDetails}
              />
            </div>
            {expandButton}
          </div>
          <ProgressLine session={session} />
        </div>
      </div>

      {expandedOpen && (
        <PlaybackExpandedPanel
          id={panelId}
          session={session}
          reasons={reasons}
          layout={layout}
          showRoute={showRoute}
          onIPLookup={onIPLookup}
          ffmpegOpen={ffmpegOpen}
          onToggleFFmpeg={toggleFFmpeg}
          rows={ffmpegRows}
          isLoading={ffmpegLogs.isLoading}
          isFetching={ffmpegLogs.isFetching}
          logsHref={ffmpegLogsHref}
        />
      )}
    </div>
  );
}

/**
 * Whether a click landed on a row or card itself, not on one of its own links
 * or buttons. Clicks that end a text selection don't count, nor do clicks
 * inside portaled menus and dialogs, which React bubbles here though they sit
 * outside the row.
 */
function isPlainSurfaceClick(event: ReactMouseEvent<HTMLElement>): boolean {
  const target = event.target as Element;
  if (!event.currentTarget.contains(target)) return false;
  if (target.closest("a, button, input, select, textarea, label, [role='button']")) return false;
  return window.getSelection()?.type !== "Range";
}

function sessionLogsHref(session: AdminSession): string {
  return `/admin/logs?playback_session_id=${encodeURIComponent(session.session_id)}&focus=playback`;
}

function sessionFFmpegLogsHref(session: AdminSession): string {
  return `${sessionLogsHref(session)}&component=ffmpeg`;
}

/** A session's control buttons and menu, with links to its logs. */
function SessionActions({ session }: { session: AdminSession }) {
  const t = useT();
  return (
    <AdminSessionActions
      session={session}
      compact
      layout="inline"
      extraMenuItems={
        <>
          <DropdownMenuItem asChild>
            <Link to={sessionLogsHref(session)}>
              <FileText className="h-4 w-4" />
              {t("web.admin.activity.row.viewLogs")}
            </Link>
          </DropdownMenuItem>
          <DropdownMenuItem asChild>
            <Link to={sessionFFmpegLogsHref(session)}>
              <Terminal className="h-4 w-4" />
              {t("web.admin.activity.row.ffmpegLogs")}
            </Link>
          </DropdownMenuItem>
        </>
      }
    />
  );
}

/** Table or cards, remembered per browser. */
function ViewToggle({
  view,
  onChange,
}: {
  view: ActivityView;
  onChange: (view: ActivityView) => void;
}) {
  const t = useT();
  const options: [ActivityView, MessageKey, typeof Rows3][] = [
    ["table", "web.admin.activity.view.table", Rows3],
    ["cards", "web.admin.activity.view.cards", LayoutGrid],
  ];
  return (
    <div
      role="group"
      aria-label={t("web.admin.activity.view.label")}
      className={SEGMENTED_GROUP_CLASS}
    >
      {options.map(([value, label, Icon]) => (
        <button
          key={value}
          type="button"
          aria-pressed={view === value}
          onClick={() => onChange(value)}
          className={segmentClass(view === value)}
        >
          <Icon aria-hidden="true" className="h-3.5 w-3.5" />
          {t(label)}
        </button>
      ))}
    </div>
  );
}

/** Sort buttons for the layouts without column headers: stacked rows and cards. */
function SortBar({
  showRoute,
  current,
  dir,
  onSort,
  className,
}: {
  showRoute: boolean;
  current: SortField;
  dir: SortDir;
  onSort: (field: SortField) => void;
  className: string;
}) {
  const t = useT();
  return (
    <div
      role="group"
      aria-label={t("web.admin.activity.sort.group")}
      className={`flex flex-wrap items-center gap-x-4 gap-y-1.5 ${className}`}
    >
      <span className="text-muted-foreground text-[0.75rem]">
        {t("web.admin.activity.sort.heading")}
      </span>
      {STACKED_SORT_FIELDS.filter(([field]) => showRoute || field !== "node").map(
        ([field, label]) => (
          <SortHeader key={field} field={field} current={current} dir={dir} onClick={onSort}>
            {t(label)}
          </SortHeader>
        ),
      )}
    </div>
  );
}

/**
 * One stream as a card: what is playing and who is watching, over the
 * poster's colors, then how the server delivers it, then where playback is.
 * A click on the card outside its links and buttons opens the details panel.
 * Closing the panel returns focus to the button that opened it, or to the
 * card's details button after a click on the card itself.
 */
function StreamCard({
  session,
  showRoute,
  onIPLookup,
  onOpenDetails,
}: {
  session: AdminSession;
  showRoute: boolean;
  onIPLookup: (ip: string) => void;
  onOpenDetails: (returnFocusTo: HTMLElement | null) => void;
}) {
  const t = useT();
  const cardRef = useRef<HTMLElement>(null);
  const detailsButtonRef = useRef<HTMLButtonElement>(null);
  const reasons = getAdaptationReasons(session);
  const subtitle = getPlaybackSessionSubtitle(session);
  const openDetails = () => {
    // A button in the card that opened the panel is focused; a click on the
    // card itself focuses nothing in it.
    const active = document.activeElement;
    const opener =
      active instanceof HTMLElement && cardRef.current?.contains(active) ? active : null;
    onOpenDetails(opener ?? detailsButtonRef.current);
  };
  return (
    <article
      ref={cardRef}
      onClick={(event) => {
        if (isPlainSurfaceClick(event)) openDetails();
      }}
      className="bg-card border-border hover:border-foreground/25 flex min-w-0 cursor-pointer flex-col overflow-hidden rounded-xl border transition-colors"
    >
      <div className="relative flex gap-3 overflow-hidden p-3">
        {session.poster_url ? (
          <img
            src={session.poster_url}
            alt=""
            aria-hidden="true"
            loading="lazy"
            decoding="async"
            className="pointer-events-none absolute inset-0 h-full w-full scale-125 object-cover opacity-25 blur-2xl"
          />
        ) : null}
        <div className="relative shrink-0">
          <Poster session={session} size="card" />
        </div>
        <div className="relative min-w-0 flex-1 space-y-1">
          <div className="min-w-0">
            <TitleLink session={session} />
            {subtitle ? (
              <div className="text-muted-foreground truncate text-[0.75rem]">{subtitle}</div>
            ) : null}
          </div>
          <ViewerCell session={session} onIPLookup={onIPLookup} />
        </div>
        <div className="relative -me-1 -mt-1 shrink-0">
          <SessionActions session={session} />
        </div>
        <CardEdgeProgress session={session} />
      </div>
      <div className="border-border/60 min-w-0 space-y-1 border-t px-3 py-2.5">
        <MethodLine
          method={classifyActivityMethod(session)}
          badge={
            showRoute ? null : (
              <SiloDirectBadge session={session} className={METHOD_LINE_BADGE_CLASS} />
            )
          }
          reasons={reasons}
          onMore={openDetails}
        />
        <ConversionLine kind="video" session={session} />
        <ConversionLine kind="audio" session={session} />
        <BitrateLine session={session} />
        {showRoute ? (
          <div className="flex min-w-0 flex-wrap gap-1 pt-0.5">
            <PlaybackRouteBadges session={session} showLocation={false} />
          </div>
        ) : null}
      </div>
      <div className="border-border/60 mt-auto flex items-center gap-2 border-t py-1.5 ps-3 pe-1.5">
        <div className="min-w-0 flex-1">
          <ProgressLine session={session} bar={false} />
        </div>
        <SessionCell session={session} />
        <button
          ref={detailsButtonRef}
          type="button"
          onClick={openDetails}
          aria-haspopup="dialog"
          aria-label={t("web.admin.activity.row.details")}
          title={t("web.admin.activity.row.details")}
          className={DETAILS_BUTTON_CLASS}
        >
          <ChevronRight aria-hidden="true" className="h-4 w-4 rtl:-scale-x-100" />
        </button>
      </div>
    </article>
  );
}

/** The delivered rate on one line, for a card, with what it is measured against. */
function BitrateLine({ session }: { session: AdminSession }) {
  const t = useT();
  const { live, source, limit } = getSessionBitrate(session);
  const reference = bitrateReference(t, limit, source);
  if (!live && !reference) return null;
  return (
    <div className="flex min-w-0 items-center gap-1.5 text-[0.75rem] tabular-nums">
      <Gauge aria-hidden="true" className="text-muted-foreground h-3 w-3 shrink-0" />
      <span className="sr-only">{t("web.admin.activity.column.bitrate")}</span>
      {live ? <span className="shrink-0">{live}</span> : null}
      {reference ? (
        <span className="text-muted-foreground min-w-0 truncate">{reference}</span>
      ) : null}
    </div>
  );
}

/**
 * A card's details, in a side panel: the same facts, ffmpeg console, and
 * actions the table shows when a row expands.
 */
function StreamDetailsSheet({
  session,
  onClose,
  onIPLookup,
  returnFocusRef,
}: {
  session: AdminSession | undefined;
  onClose: () => void;
  onIPLookup: (ip: string) => void;
  /** Focused when the panel closes; the panel opens from no Radix trigger. */
  returnFocusRef: RefObject<HTMLElement | null>;
}) {
  const t = useT();
  const panelId = useId();
  const sessionId = session?.session_id ?? null;
  // The last session shown, which the panel keeps while it slides closed.
  const [shown, setShown] = useState(session);
  if (session !== undefined && session !== shown) {
    setShown(session);
  }
  // Closed again once the panel has finished closing (onCloseAutoFocus), so the
  // next details start with it closed and it doesn't collapse mid-slide.
  const [ffmpegOpen, setFFmpegOpen] = useState(false);
  const ffmpegLogs = useOperationalLogs(
    { playback_session_id: shown?.session_id ?? "", component: "ffmpeg", limit: 12 },
    ffmpegOpen && sessionId !== null,
  );

  return (
    <Sheet
      open={session !== undefined}
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <SheetContent
        side="right"
        className="flex w-full flex-col gap-0 overflow-hidden p-0 sm:max-w-xl"
        onCloseAutoFocus={(event) => {
          setFFmpegOpen(false);
          // A card that left the list (its stream ended) can't take focus back.
          const target = returnFocusRef.current;
          if (target?.isConnected) {
            event.preventDefault();
            target.focus();
          }
        }}
      >
        {shown ? (
          <>
            <SheetHeader className="border-border/70 flex-row items-start gap-3 border-b px-5 py-4">
              <Poster session={shown} size="stacked" />
              <div className="min-w-0 flex-1 space-y-1 pe-8">
                <SheetTitle dir="auto" className="bidi-text truncate text-base font-bold">
                  {getDisplayTitle(shown, t)}
                </SheetTitle>
                <SheetDescription dir="auto" className="truncate text-xs">
                  {[
                    getPlaybackSessionSubtitle(shown),
                    shown.username || t("web.admin.activity.userFallback", { id: shown.user_id }),
                  ]
                    .filter(Boolean)
                    .join(` ${MIDDLE_DOT} `)}
                </SheetDescription>
                <ProgressLine session={shown} />
              </div>
            </SheetHeader>
            <div className="@container min-h-0 flex-1 overflow-y-auto">
              <PlaybackExpandedPanel
                id={panelId}
                session={shown}
                reasons={getAdaptationReasons(shown)}
                layout={TABLE_LAYOUT}
                showRoute={false}
                onIPLookup={onIPLookup}
                ffmpegOpen={ffmpegOpen}
                onToggleFFmpeg={() => setFFmpegOpen((open) => !open)}
                rows={ffmpegLogs.data?.entries ?? []}
                isLoading={ffmpegLogs.isLoading}
                isFetching={ffmpegLogs.isFetching}
                logsHref={sessionFFmpegLogsHref(shown)}
              />
            </div>
            <div className="border-border/70 flex justify-end border-t px-4 py-2.5">
              <SessionActions session={shown} />
            </div>
          </>
        ) : null}
      </SheetContent>
    </Sheet>
  );
}

const POSTER_BOX = {
  table: "h-12 w-8",
  stacked: "h-[60px] w-10",
  card: "h-24 w-16",
} as const;

function Poster({ session, size }: { session: AdminSession; size: keyof typeof POSTER_BOX }) {
  const box = POSTER_BOX[size];
  return session.poster_url ? (
    <img
      src={session.poster_url}
      alt=""
      loading="lazy"
      decoding="async"
      className={`${box} bg-surface shrink-0 rounded-sm object-cover`}
    />
  ) : (
    <div aria-hidden="true" className={`${box} bg-surface shrink-0 rounded-sm`} />
  );
}

function TitleLink({ session }: { session: AdminSession }) {
  const t = useT();
  const title = getDisplayTitle(session, t);
  const itemHref = session.media_item_id ? `/item/${session.media_item_id}` : "";
  return itemHref ? (
    <Link
      to={itemHref}
      title={title}
      dir="auto"
      className={`${ROW_LINK_CLASS} flow-root w-fit max-w-full text-[0.8125rem] font-medium`}
    >
      <RowLinkText className="bidi-text">{title}</RowLinkText>
    </Link>
  ) : (
    <div title={title} dir="auto" className="bidi-text truncate text-[0.8125rem] font-medium">
      {title}
    </div>
  );
}

function MediaCell({ session }: { session: AdminSession }) {
  const subtitle = getPlaybackSessionSubtitle(session);
  return (
    <div className="flex min-w-0 items-center gap-2.5">
      <Poster session={session} size="table" />
      <div className="min-w-0 flex-1">
        <TitleLink session={session} />
        {subtitle ? (
          <div className="text-muted-foreground truncate text-[0.75rem]">{subtitle}</div>
        ) : null}
        <ProgressLine session={session} />
      </div>
    </div>
  );
}

/** A card's progress bar along its bottom edge; its own component so the live tick re-renders only the bar. */
function CardEdgeProgress({ session }: { session: AdminSession }) {
  const progress = getPlaybackProgress(session, useLivePlaybackPosition(session));
  if (progress === null) return null;
  return (
    <span aria-hidden="true" className="bg-border/70 absolute inset-x-0 bottom-0 h-0.5">
      <span
        className={`block h-full ${session.is_paused ? "bg-warning" : "bg-primary"}`}
        style={{ width: `${progress * 100}%` }}
      />
    </span>
  );
}

/**
 * Position through the title, with a bar, and whether the viewer paused. The
 * bar narrows before anything wraps; past that the line wraps, so its end
 * (usually the pause label) never paints over the next column. When the
 * position alone is wider than the column (a large minimum font size), it
 * wraps at the " / ", and a one-word pause label drops below its icon rather
 * than breaking mid-word. A card draws its bar along its own edge, so it
 * leaves this one out.
 */
function ProgressLine({ session, bar = true }: { session: AdminSession; bar?: boolean }) {
  const t = useT();
  const position = useLivePlaybackPosition(session);
  const progress = getPlaybackProgress(session, position);
  return (
    <div className="text-muted-foreground flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 text-[0.6875rem]">
      {bar && progress !== null ? (
        <span
          aria-hidden="true"
          className="bg-border h-1 max-w-14 min-w-9 flex-1 overflow-hidden rounded-full"
        >
          <span
            className={`block h-full rounded-full ${session.is_paused ? "bg-warning" : "bg-primary"}`}
            style={{ width: `${progress * 100}%` }}
          />
        </span>
      ) : null}
      <span className="max-w-full shrink-0 tabular-nums">
        {formatPlaybackPosition(session, position)}
      </span>
      {session.is_paused ? (
        <span className="text-warning inline-flex max-w-full shrink-0 flex-wrap items-center gap-1 font-medium">
          <Pause aria-hidden="true" className="h-3 w-3 shrink-0" />
          {t("web.admin.activity.row.paused")}
        </span>
      ) : (
        <span className="inline-flex shrink-0 items-center">
          <Play aria-hidden="true" className="h-3 w-3" />
          <span className="sr-only">{t("web.admin.activity.row.playing")}</span>
        </span>
      )}
    </div>
  );
}

/** The household profile playing, which can differ from the account's name. */
function ProfilePill({ session }: { session: AdminSession }) {
  const profile = session.profile_name?.trim() || session.profile_id?.trim();
  return profile ? (
    <span
      title={profile}
      dir="auto"
      className="border-primary/30 bg-primary/10 text-primary max-w-[7rem] shrink-0 truncate rounded border px-1.5 py-0.5 text-[0.625rem] leading-none"
    >
      {profile}
    </span>
  ) : null;
}

function ViewerCell({
  session,
  onIPLookup,
}: {
  session: AdminSession;
  onIPLookup: (ip: string) => void;
}) {
  const t = useT();
  const username =
    session.username || t("web.admin.activity.userFallback", { id: session.user_id });
  const clientLabel = getSessionClientLabel(session);
  // The row stays compact; the channel and user agent live in the tooltip
  // and in the expanded panel.
  const clientLabelFull = getSessionClientLabelFull(session);
  const clientUserAgent = session.client_user_agent?.trim() || "";
  const clientTitle = clientUserAgent
    ? `${clientLabelFull || clientLabel} — ${clientUserAgent}`
    : clientLabelFull || clientLabel;
  const clientIP = session.client_ip?.trim() || "";
  // A long IPv6 address truncates, so the tooltip carries the whole address.
  const clientIPTitle = `${clientIP} — ${t("web.admin.activity.ipLookup.heading")}`;
  const location =
    session.stream_location === "local"
      ? t("web.player.routeBadge.local")
      : session.stream_location === "remote"
        ? t("web.player.routeBadge.remote")
        : "";
  return (
    <div className="min-w-0">
      <div className="flex min-w-0 items-center gap-1.5">
        <Link
          to={`/admin/users/${session.user_id}`}
          title={username}
          dir="auto"
          className={`${ROW_LINK_CLASS} min-w-0 text-[0.8125rem] font-medium`}
        >
          <RowLinkText>{username}</RowLinkText>
        </Link>
        <ProfilePill session={session} />
      </div>
      <div className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-[0.75rem]">
        <JellyfinSessionPill session={session} />
        {clientLabel ? (
          <span title={clientTitle} dir="auto" className="truncate">
            {clientLabel}
          </span>
        ) : null}
      </div>
      {(location || clientIP) && (
        <div className="text-muted-foreground flex min-w-0 items-center gap-1.5 text-[0.6875rem]">
          {location ? <span className="shrink-0">{location}</span> : null}
          {location && clientIP ? (
            <span aria-hidden="true" className="shrink-0">
              {MIDDLE_DOT}
            </span>
          ) : null}
          {clientIP ? (
            <button
              type="button"
              onClick={() => onIPLookup(clientIP)}
              title={clientIPTitle}
              dir="ltr"
              className={`${ROW_LINK_CLASS} min-w-0 tabular-nums`}
            >
              <RowLinkText>{clientIP}</RowLinkText>
            </button>
          ) : null}
        </div>
      )}
    </div>
  );
}

/** Sizes a badge to match the method badge it follows in a MethodLine. */
const METHOD_LINE_BADGE_CLASS = "text-[0.625rem] leading-none";

/**
 * The whole-session method, the first reason it isn't direct play, and a
 * button for the rest, which the details list with explanations. A table row
 * expands its details in place and passes `expanded` and `panelId`; a card
 * opens them in a side panel and passes neither.
 */
function MethodLine({
  method,
  badge,
  reasons,
  expanded,
  panelId,
  onMore,
}: {
  method: string;
  /** Shown after the method, unless a route shown beside the line carries it. */
  badge?: ReactNode;
  reasons: AdaptationReason[];
  expanded?: boolean;
  panelId?: string;
  onMore: () => void;
}) {
  const t = useT();
  const [first, ...rest] = reasons;
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5">
      <ActivityMethodBadge method={method} />
      {badge}
      {first ? (
        <span title={first.description} className="min-w-0 truncate text-[0.75rem]">
          {first.label}
        </span>
      ) : null}
      {rest.length > 0 ? (
        <button
          type="button"
          data-row-toggle
          onClick={onMore}
          aria-expanded={expanded}
          aria-controls={expanded ? panelId : undefined}
          aria-haspopup={expanded === undefined ? "dialog" : undefined}
          aria-label={t("web.admin.activity.row.moreReasonsLabel", {
            count: rest.length,
            count_text: rest.length,
          })}
          title={joinList(rest.map((reason) => reason.label))}
          className="text-muted-foreground hover:text-foreground border-border shrink-0 rounded border px-1 text-[0.6875rem] leading-4 tabular-nums transition-colors"
        >
          {t("web.admin.activity.row.moreReasons", { count_text: rest.length })}
        </button>
      ) : null}
    </div>
  );
}

/**
 * One stream as "source → delivered" when the server converts it, or just the
 * source, muted, when it reaches the viewer untouched. The encoder (hardware
 * or software) follows a video transcode.
 */
function ConversionLine({ kind, session }: { kind: "video" | "audio"; session: AdminSession }) {
  const t = useT();
  const conversion: StreamConversion =
    kind === "video" ? getVideoConversion(session) : getAudioConversion(session);
  const Icon = kind === "video" ? Film : AudioLines;
  const mode =
    kind === "video" && conversion.delivered ? formatTranscodeModeSummary(session) : null;
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5 text-[0.75rem]">
      <span className="flex min-w-0 items-center gap-1.5">
        <Icon aria-hidden="true" className="text-muted-foreground h-3 w-3 shrink-0" />
        <span className="sr-only">
          {kind === "video" ? t("web.admin.activity.row.video") : t("web.admin.activity.row.audio")}
        </span>
        <span className={`min-w-0 truncate ${conversion.delivered ? "" : "text-muted-foreground"}`}>
          {conversion.delivered
            ? t("web.admin.activity.detail.conversion", {
                source: conversion.source,
                output: conversion.delivered,
              })
            : conversion.source}
        </span>
      </span>
      {mode ? (
        <span
          title={mode}
          className="border-border text-muted-foreground max-w-full min-w-0 shrink-0 truncate rounded border px-1 text-[0.625rem] leading-normal"
        >
          {mode}
        </span>
      ) : null}
    </div>
  );
}

function SessionCell({ session }: { session: AdminSession }) {
  const t = useT();
  const elapsed = getElapsed(session.started_at);
  return (
    <div className="min-w-0 text-end">
      <div
        title={t("web.admin.activity.row.sessionActive", { elapsed })}
        className="inline-flex items-center gap-1 text-[0.75rem] tabular-nums"
      >
        <Clock aria-hidden="true" className="text-muted-foreground h-3 w-3" />
        <span className="sr-only">{t("web.admin.activity.row.sessionActive", { elapsed })}</span>
        <span aria-hidden="true">{elapsed}</span>
      </div>
    </div>
  );
}

/**
 * The rate the viewer receives now, over the source's bitrate and, for a
 * transcode, the ceiling it encodes to. The bar is the delivered share of the
 * source: full for an untouched file, short when the route squeezes it.
 */
function BitrateCell({ session }: { session: AdminSession }) {
  const t = useT();
  const { live, source, limit, share } = getSessionBitrate(session);
  const reference = bitrateReference(t, limit, source);
  return (
    <div className="min-w-0 tabular-nums">
      {live ? <div className="truncate text-[0.75rem]">{live}</div> : null}
      {reference ? (
        <div className="text-muted-foreground text-[0.6875rem] leading-snug">{reference}</div>
      ) : null}
      {share !== null ? (
        <div
          aria-hidden="true"
          className="bg-border mt-1 h-1 max-w-32 overflow-hidden rounded-full"
        >
          <div
            className={`h-full rounded-full ${limit ? "bg-warning" : "bg-success"}`}
            style={{ width: `${share * 100}%` }}
          />
        </div>
      ) : null}
    </div>
  );
}

/** What the delivered rate is measured against: a transcode's limit, the source, or both. */
function bitrateReference(t: Translate, limit: string | null, source: string | null): string {
  if (limit && source) return t("web.admin.activity.bitrate.limitAndSource", { limit, source });
  if (limit) return t("web.admin.activity.bitrate.limit", { rate: limit });
  if (source) return t("web.admin.activity.bitrate.source", { rate: source });
  return "";
}

function ActivityMethodBadge({ method }: { method: string }) {
  const t = useT();
  const meta = activityMethodMeta(method);
  return (
    <span
      aria-label={t("web.admin.activity.row.methodBadge", { method: meta.label })}
      title={meta.description}
      className={`inline-flex max-w-full min-w-0 shrink-0 rounded border px-1.5 py-0.5 text-[0.625rem] leading-snug font-semibold ${meta.badgeClass}`}
    >
      <span className="truncate">{meta.label}</span>
    </span>
  );
}

function PlaybackExpandedPanel({
  id,
  session,
  reasons,
  layout,
  showRoute,
  onIPLookup,
  ffmpegOpen,
  onToggleFFmpeg,
  rows,
  isLoading,
  isFetching,
  logsHref,
}: {
  id: string;
  session: AdminSession;
  reasons: AdaptationReason[];
  layout: TableLayout;
  /** Whether the table row has a route column. */
  showRoute: boolean;
  onIPLookup: (ip: string) => void;
  ffmpegOpen: boolean;
  onToggleFFmpeg: () => void;
  rows: OperationalLogEntry[];
  isLoading: boolean;
  isFetching: boolean;
  logsHref: string;
}) {
  const t = useT();
  const videoDecision = normalizeStreamDecision(session.video_decision || session.play_method);
  const audioDecision = normalizeStreamDecision(
    session.audio_decision || (session.transcode_audio ? "transcode" : session.play_method),
  );
  const method = classifyActivityMethod(session);
  const transcodeMode = formatTranscodeModeSummary(session);
  const toneMap = formatToneMapSummary(session);
  const clientIP = session.client_ip?.trim() || "";
  const bitrate = getSessionBitrate(session);
  const clientLabel = getSessionClientLabelFull(session) || t("web.admin.activity.client.unknown");
  const userAgent = session.client_user_agent?.trim() || "";
  const devicePlatform = session.device_platform?.trim() || "";
  const deviceID = session.device_id?.trim() || "";

  return (
    <div id={id} className="border-border/40 bg-surface/30 space-y-4 border-t px-4 py-3">
      <div className={`grid gap-x-5 gap-y-4 text-[0.75rem] ${layout.panel}`}>
        <div className="min-w-0 space-y-4">
          <dl className={FACT_LIST_CLASS}>
            <dt className="text-muted-foreground">{t("web.admin.activity.panel.decision")}</dt>
            <dd className="min-w-0">
              <span className="inline-flex flex-wrap items-center gap-x-2 gap-y-0.5">
                <ActivityMethodBadge method={method} />
                <span>{activityMethodMeta(method).description}</span>
              </span>
            </dd>
            {reasons.length > 0 ? (
              <>
                <dt className="text-muted-foreground">{t("web.admin.activity.panel.reasons")}</dt>
                <dd className="min-w-0">
                  <ul className="space-y-0.5">
                    {reasons.map((reason) => (
                      <li key={reason.code} className="flex flex-col leading-snug sm:block">
                        <span className="font-medium">{reason.label}</span>
                        <span className="text-muted-foreground sm:ms-2">{reason.description}</span>
                      </li>
                    ))}
                  </ul>
                </dd>
              </>
            ) : null}
          </dl>

          <table className="w-full text-start">
            <thead>
              <tr className="text-muted-foreground">
                <th scope="col" className="pb-1 text-start font-normal sm:w-36">
                  <span className="sr-only">{t("web.admin.activity.panel.streamDetails")}</span>
                </th>
                <th scope="col" className="pb-1 text-start font-normal">
                  {t("web.admin.activity.detail.source")}
                </th>
                <th scope="col" className="pb-1 text-start font-normal">
                  {t("web.admin.activity.detail.delivered")}
                </th>
              </tr>
            </thead>
            <tbody className="align-top">
              <StreamDetailRow
                label={t("web.admin.activity.row.video")}
                decision={videoDecision}
                source={formatVideoSummary(session)}
                delivered={formatDeliveredVideoSummary(session)}
                tags={[
                  ...(videoDecision === "transcode" ? [transcodeMode, toneMap?.badge] : []),
                  formatRequestedSourceSwitch(session),
                ]}
              />
              <StreamDetailRow
                label={t("web.admin.activity.row.audio")}
                decision={audioDecision}
                source={formatAudioSummary(session)}
                delivered={formatDeliveredAudioSummary(session)}
                tags={
                  audioDecision === "transcode" && videoDecision !== "transcode"
                    ? [transcodeMode]
                    : []
                }
              />
              <StreamDetailRow
                label={t("web.admin.activity.row.container")}
                decision={normalizeContainerDecision(session.play_method)}
                source={formatSourceContainerSummary(session)}
                delivered={formatDeliveredContainerSummary(session)}
                tags={[]}
              />
              {bitrate.live || bitrate.source ? (
                <StreamDetailRow
                  label={t("web.admin.activity.column.bitrate")}
                  source={bitrate.source ?? ""}
                  delivered={bitrate.live ?? ""}
                  tags={[
                    bitrate.limit
                      ? t("web.admin.activity.bitrate.limit", { rate: bitrate.limit })
                      : null,
                  ]}
                />
              ) : null}
            </tbody>
          </table>
        </div>

        <section className={`min-w-0 ${layout.panelColumn}`}>
          <h3 className={PANEL_HEADING_CLASS}>{t("web.admin.activity.client.heading")}</h3>
          <dl className={SIDE_FACT_LIST_CLASS}>
            <dt className="text-muted-foreground">{t("web.admin.activity.client.app")}</dt>
            <dd className="min-w-0 break-words">{clientLabel}</dd>
            {devicePlatform || deviceID ? (
              <>
                <dt className="text-muted-foreground">{t("web.admin.activity.client.device")}</dt>
                <dd className="min-w-0">
                  {devicePlatform ? <div className="break-words">{devicePlatform}</div> : null}
                  {deviceID ? (
                    <div className="text-muted-foreground font-mono text-[0.6875rem] break-all">
                      {deviceID}
                    </div>
                  ) : null}
                </dd>
              </>
            ) : null}
            {userAgent ? (
              <>
                <dt className="text-muted-foreground">{t("web.admin.activity.client.agent")}</dt>
                <dd className="text-muted-foreground min-w-0 text-[0.6875rem] break-words">
                  {userAgent}
                </dd>
              </>
            ) : null}
          </dl>
          {/* A table row with a route column already shows the route. */}
          <dl className={`${SIDE_FACT_LIST_CLASS} ${showRoute ? layout.stacked : ""} mt-1`}>
            <dt className="text-muted-foreground">{t("web.admin.activity.column.route")}</dt>
            <dd className="flex min-w-0 flex-wrap items-center gap-1">
              <PlaybackRouteBadges session={session} />
              {clientIP ? (
                <button
                  type="button"
                  onClick={() => onIPLookup(clientIP)}
                  title={t("web.admin.activity.ipLookup.heading")}
                  className={`${ROW_LINK_CLASS} ms-1 tabular-nums`}
                >
                  <span dir="ltr">{clientIP}</span>
                </button>
              ) : null}
            </dd>
          </dl>
        </section>

        <section className={`min-w-0 ${layout.panelColumn}`}>
          <h3 className={PANEL_HEADING_CLASS}>{t("web.admin.activity.session.heading")}</h3>
          <dl className={SIDE_FACT_LIST_CLASS}>
            <dt className="text-muted-foreground">{t("web.admin.activity.session.started")}</dt>
            <dd className="min-w-0 tabular-nums">
              {t("web.admin.activity.session.startedAgo", {
                time: formatTime(session.started_at),
                elapsed: getElapsed(session.started_at),
              })}
            </dd>
            <dt className="text-muted-foreground">{t("web.admin.activity.session.lastReport")}</dt>
            <dd className="min-w-0 tabular-nums">
              {t("web.admin.activity.session.lastReportAgo", {
                elapsed: getElapsed(session.updated_at),
              })}
            </dd>
            <dt className="text-muted-foreground">
              {t("web.admin.activity.session.remoteControl")}
            </dt>
            <dd
              className={`min-w-0 ${session.has_playback_control ? "" : "text-muted-foreground"}`}
            >
              {session.has_playback_control
                ? t("web.admin.activity.session.remoteControlAvailable")
                : t("web.admin.activity.session.remoteControlUnavailable")}
            </dd>
            <dt className="text-muted-foreground">{t("web.admin.activity.session.id")}</dt>
            <dd className="text-muted-foreground min-w-0 font-mono text-[0.6875rem] break-all">
              {session.session_id}
            </dd>
          </dl>
        </section>
      </div>

      <div className={`${layout.stacked} flex flex-wrap gap-2`}>
        <Button variant="outline" size="sm" onClick={onToggleFFmpeg}>
          <Terminal className="h-3.5 w-3.5" />
          {ffmpegOpen ? t("web.admin.activity.row.hideFfmpeg") : t("web.admin.activity.row.ffmpeg")}
        </Button>
      </div>

      {ffmpegOpen ? (
        <FFmpegConsole
          rows={rows}
          isLoading={isLoading}
          isFetching={isFetching}
          logsHref={logsHref}
        />
      ) : null}
    </div>
  );
}

// The decision list and the stream table share one label column, so they line
// up; the client and session lists sit in narrower columns beside them.
const FACT_LIST_CLASS = "grid grid-cols-[6rem_1fr] gap-y-1 sm:grid-cols-[9rem_1fr] [&>dt]:pe-3";
const SIDE_FACT_LIST_CLASS =
  "grid grid-cols-[6rem_1fr] gap-y-1 sm:grid-cols-[7rem_1fr] [&>dt]:pe-3";
const PANEL_HEADING_CLASS = "text-muted-foreground mb-1.5 text-[0.6875rem] font-medium";

function StreamDetailRow({
  label,
  decision,
  source,
  delivered,
  tags,
}: {
  label: string;
  /** Absent for a row that compares values rather than a stream the route handles. */
  decision?: string;
  source: string;
  delivered: string;
  tags: (string | null | undefined)[];
}) {
  return (
    <tr>
      <th scope="row" className="py-0.5 pe-3 text-start font-normal">
        <span className="inline-flex items-center gap-1.5">
          <span>{label}</span>
          {decision ? (
            <span
              className={`inline-flex rounded border px-1 py-0.5 text-[0.625rem] leading-none font-semibold ${decisionBadgeClass(decision)}`}
            >
              {formatDecisionLabel(decision)}
            </span>
          ) : null}
        </span>
      </th>
      <td className="text-muted-foreground py-0.5 pe-3 break-words">{source}</td>
      <td className="py-0.5 break-words">
        {delivered}
        {tags.filter(Boolean).map((tag) => (
          <span
            key={tag}
            className="border-border text-muted-foreground ms-1.5 inline-block rounded border px-1 text-[0.625rem] leading-4"
          >
            {tag}
          </span>
        ))}
      </td>
    </tr>
  );
}

function FFmpegConsole({
  rows,
  isLoading,
  isFetching,
  logsHref,
}: {
  rows: OperationalLogEntry[];
  isLoading: boolean;
  isFetching: boolean;
  logsHref: string;
}) {
  const t = useT();
  return (
    <div className="terminal-surface space-y-2">
      <div className="flex items-center justify-between gap-3">
        <span className="text-muted-foreground text-[0.6875rem]">
          {isFetching ? t("web.admin.activity.panel.refreshing") : null}
        </span>
        <Link
          to={logsHref}
          className="text-[0.6875rem] font-medium text-[var(--terminal-fg)] hover:text-[var(--terminal-fg)]/80"
        >
          {t("web.admin.activity.panel.openFfmpegLogs")}
        </Link>
      </div>
      <div className="overflow-hidden rounded-xl border border-[var(--terminal-border)] bg-[var(--terminal-bg)]">
        {isLoading ? (
          <div className="px-4 py-6 font-mono text-[0.6875rem] text-[var(--terminal-muted)]">
            {t("web.admin.activity.panel.loadingFfmpeg")}
          </div>
        ) : rows.length === 0 ? (
          <div className="px-4 py-6 font-mono text-[0.6875rem] text-[var(--terminal-muted)]">
            {t("web.admin.activity.panel.noFfmpegRows")}
          </div>
        ) : (
          <div data-row-scroller className="max-h-64 overflow-y-auto">
            {rows.map((row) => (
              <div
                key={row.id}
                className="grid grid-cols-[120px_1fr] gap-3 border-b border-[var(--terminal-border)]/30 px-4 py-2.5 last:border-b-0"
              >
                <div className="space-y-1">
                  <div className="font-mono text-[0.625rem] text-[var(--terminal-muted)]">
                    {formatTimeOnly(row.timestamp)}
                  </div>
                  <div className="text-[0.625rem] text-[var(--terminal-muted)]/60">
                    {row.message.includes("stderr")
                      ? t("web.admin.activity.panel.stderr")
                      : t("web.admin.activity.panel.event")}
                  </div>
                </div>
                <div className="min-w-0">
                  <div className="font-mono text-[0.6875rem] leading-5 break-words text-[var(--terminal-fg)]">
                    {ffmpegRowText(row)}
                  </div>
                  <div className="mt-1 flex flex-wrap gap-x-3 gap-y-1 text-[0.625rem] text-[var(--terminal-muted)]/60">
                    {row.node_id && <span>{row.node_id}</span>}
                    {stringAttr(row, "target_resolution") !== "-" && (
                      <span>{stringAttr(row, "target_resolution")}</span>
                    )}
                    {stringAttr(row, "hw_accel") !== "-" && (
                      <span>{stringAttr(row, "hw_accel")}</span>
                    )}
                    {stringAttr(row, "restart_count") !== "-" && (
                      <span>
                        {t("web.admin.activity.panel.restart", {
                          count: stringAttr(row, "restart_count"),
                        })}
                      </span>
                    )}
                  </div>
                </div>
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}

/**
 * Who has used an address recently. Opened from the toolbar or from a session's
 * address, which it looks up straight away.
 */
function IPLookupDialog({
  open,
  onOpenChange,
  seed,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  seed: string;
}) {
  const t = useT();
  const [ipSearch, setIPSearch] = useState(seed);
  const [activeIP, setActiveIP] = useState(seed);
  const [seen, setSeen] = useState({ open, seed });
  if (seen.open !== open || seen.seed !== seed) {
    // A new opening starts from the address it was opened for.
    setSeen({ open, seed });
    if (open) {
      setIPSearch(seed);
      setActiveIP(seed);
    }
  }
  const ipHistory = useIPUsers(activeIP);
  const { data: ipUsers = [], isLoading: ipLoading } = ipHistory;
  const reloadHistoryButton = (
    <Button onClick={() => void ipHistory.restart()}>
      {t("web.admin.activity.ipLookup.reload")}
    </Button>
  );

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{t("web.admin.activity.ipLookup.heading")}</DialogTitle>
        </DialogHeader>
        <form
          onSubmit={(e) => {
            e.preventDefault();
            setActiveIP(ipSearch.trim());
          }}
          className="flex items-center gap-2"
        >
          <Input
            type="text"
            placeholder={t("web.admin.activity.ipLookup.placeholder")}
            aria-label={t("web.admin.activity.ipLookup.placeholder")}
            dir={ipSearch ? "ltr" : undefined}
            value={ipSearch}
            onChange={(e) => setIPSearch(e.target.value)}
            className="placeholder:font-ui max-w-xs font-mono text-sm"
          />
          <Button type="submit" variant="outline" size="sm" disabled={!ipSearch.trim()}>
            <Search className="me-1 h-3.5 w-3.5" />
            {t("web.admin.activity.ipLookup.submit")}
          </Button>
        </form>
        {activeIP && (
          <div className="max-h-[60vh] overflow-y-auto">
            {ipLoading ? (
              <p className="text-muted-foreground text-sm">
                {t("web.admin.activity.ipLookup.searching")}
              </p>
            ) : ipHistory.isError && ipUsers.length === 0 ? (
              <p role="alert">
                {t("web.admin.activity.ipLookup.loadError")} {reloadHistoryButton}
              </p>
            ) : ipUsers.length === 0 ? (
              <p className="text-muted-foreground text-sm">
                {t("web.admin.activity.ipLookup.empty", { ip: activeIP })}
              </p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t("web.admin.activity.ipLookup.column.user")}</TableHead>
                    <TableHead>{t("web.admin.activity.ipLookup.column.firstSeen")}</TableHead>
                    <TableHead>{t("web.admin.activity.ipLookup.column.lastSeen")}</TableHead>
                    <TableHead className="text-end">
                      {t("web.admin.activity.ipLookup.column.requests")}
                    </TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {ipUsers.map((entry: IPUserEntry) => (
                    <TableRow key={entry.user_id}>
                      <TableCell>
                        <Link
                          to={`/admin/users/${entry.user_id}`}
                          className="text-primary font-medium hover:underline"
                        >
                          {entry.username ||
                            t("web.admin.activity.userFallback", { id: entry.user_id })}
                        </Link>
                      </TableCell>
                      <TableCell className="text-sm">{formatDateTime(entry.first_seen)}</TableCell>
                      <TableCell className="text-sm">{formatDateTime(entry.last_seen)}</TableCell>
                      <TableCell className="text-end">
                        {entry.request_count.toLocaleString(formatLocale())}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
            {ipHistory.isError && ipUsers.length > 0 && (
              <p role="alert">
                {t("web.admin.activity.ipLookup.loadMoreError")} {reloadHistoryButton}
              </p>
            )}
            {ipHistory.hasNextPage && (
              <Button
                disabled={ipHistory.isFetchingNextPage}
                onClick={() => void ipHistory.fetchNextPage()}
              >
                {t("web.admin.activity.ipLookup.loadMore")}
              </Button>
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}

function SortHeader({
  field,
  current,
  dir,
  onClick,
  children,
  className = "",
}: {
  field: SortField;
  current: SortField;
  dir: SortDir;
  onClick: (field: SortField) => void;
  children: ReactNode;
  className?: string;
}) {
  const active = current === field;
  return (
    <button
      type="button"
      onClick={() => onClick(field)}
      className={`text-muted-foreground flex items-center gap-1 text-[0.75rem] font-medium transition-colors ${
        active ? "text-foreground" : "hover:text-foreground"
      } ${className}`}
    >
      {children}
      {active && (
        <span aria-hidden="true" className="text-[0.5625rem]">
          {dir === "asc" ? SORT_ASC_MARK : SORT_DESC_MARK}
        </span>
      )}
    </button>
  );
}

function formatConnectionState(state: "connecting" | "live" | "disconnected", t: Translate) {
  switch (state) {
    case "connecting":
      return t("web.admin.activity.realtime.connecting");
    case "live":
      return t("web.admin.activity.realtime.live");
    default:
      return t("web.admin.activity.realtime.disconnected");
  }
}

function ffmpegRowText(entry: OperationalLogEntry) {
  const line = stringAttr(entry, "ffmpeg_line");
  if (line !== "-") return line;
  const event = stringAttr(entry, "ffmpeg_event");
  if (event !== "-") return event;
  return entry.message;
}

function formatTimeOnly(value: string) {
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return formatTime(date, { second: "2-digit" });
}

function EmptyState({ hasData }: { hasData: boolean }) {
  const t = useT();
  return (
    <div className="text-muted-foreground flex flex-col items-center justify-center py-20 text-sm">
      {hasData ? (
        <>
          <Filter className="mb-3 h-8 w-8 opacity-20" />
          <span>{t("web.admin.activity.empty.noMatches")}</span>
        </>
      ) : (
        <>
          <Play className="mb-3 h-8 w-8 opacity-20" />
          <span>{t("web.admin.activity.page.noStreams")}</span>
        </>
      )}
    </div>
  );
}

// --- Helpers ---

function getDisplayTitle(
  session: AdminSession,
  t: (id: MessageKey, values?: TextValues) => string,
): string {
  if (isEpisodeSession(session)) {
    return session.series_title;
  }
  return session.media_title || t("web.common.activity.title.file", { id: session.media_file_id });
}

function getElapsed(dateStr: string): string {
  const diff = Math.max(0, Date.now() - new Date(dateStr).getTime());
  const totalSec = Math.floor(diff / 1000);
  const h = Math.floor(totalSec / 3600);
  const m = Math.floor((totalSec % 3600) / 60);
  const s = totalSec % 60;
  if (h > 0) return numberText(`${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`);
  return numberText(`${m}:${String(s).padStart(2, "0")}`);
}

function stringAttr(entry: OperationalLogEntry, key: string) {
  const value = entry.attrs?.[key];
  if (typeof value === "string" && value.length > 0) return value;
  if (typeof value === "number") return String(value);
  return "-";
}
