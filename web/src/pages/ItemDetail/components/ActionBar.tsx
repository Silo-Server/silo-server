import {
  type ComponentProps,
  Fragment,
  type FocusEvent as ReactFocusEvent,
  type KeyboardEvent,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
  useCallback,
  useContext,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { createPortal } from "react-dom";
import { DialogPortalsSuspended } from "@/components/ui/portal-container-context";
import { useLocation, useNavigate } from "react-router";
import { useQueryClient } from "@tanstack/react-query";
import {
  type LucideIcon,
  Heart,
  Plus,
  Check,
  ChevronRight,
  ChevronDown,
  Download,
  ExternalLink,
  Flag,
  FolderPlus,
  GalleryHorizontal,
  Inbox,
  Info,
  Loader2,
  MoreVertical,
  Play,
  RefreshCw,
  ListOrdered,
  Scissors,
  RotateCcw,
  Shuffle,
  ShieldCheck,
  Tags,
  Eye,
  ThumbsDown,
  UsersRound,
  Hand,
  Wrench,
  Zap,
} from "lucide-react";
import { cn } from "@/lib/utils";
import { numberText, type Translate, useT } from "@/i18n";
import AddToCollectionDialog from "@/components/AddToCollectionDialog";
import { Button } from "@/components/ui/button";
import { Popover, PopoverAnchor, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { buildPlaybackHistoryHref } from "@/lib/mediaNavigation";
import type { FileVersion, PlaybackVariant } from "@/api/types";
import { canReportIssues, type IssueTarget, type IssueTargetKind } from "@/api/v2/issues";
import { ReportProblemDialog } from "@/components/issues/ReportProblemDialog";
import { useIssueStatus } from "@/hooks/queries/issues";
import {
  fetchWatchDetail,
  type RedetectMarkersKind,
  type RefreshItemMetadataMode,
} from "@/hooks/queries/items";
import { itemKeys } from "@/hooks/queries/keys";
import { useIntentPrefetch } from "@/hooks/useIntentPrefetch";
import type {
  PlayerSubtitleTrackSignature,
  PrePlaySubtitleSelection,
  SubtitleMode,
} from "@/player/types";
import RefreshMetadataDialog from "@/components/RefreshMetadataDialog";
import { MarkerEditor } from "@/components/markers/MarkerEditor";
import RedetectMarkersDialog from "@/components/markers/RedetectMarkersDialog";
import { TrickplayStatusDialog } from "@/components/admin/trickplay/TrickplayStatusDialog";
import StarRating from "@/components/StarRating";
import { MediaActionIcon } from "@/components/mediaActionIcons";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";
import { parseWatchHref } from "@/pages/watchRouteHelpers";
import VersionDropdown from "./VersionDropdown";
import { reportProblemVersions } from "./reportProblemVersions";
import AudioTracksPopover from "./AudioTracksPopover";
import SubtitlesPopover from "./SubtitlesPopover";
import { isRightToLeft, readingArrowKey } from "@/lib/direction";

// Keep hover feedback on the compositor. Repainting these controls while the detail backdrop is
// animating can stall the main thread on image-heavy movie and series pages.
const responsivePrimaryActionClass =
  "transform-gpu transition-transform duration-150 motion-safe:hover:scale-[1.02] motion-safe:active:scale-[0.98]";
const responsivePlayActionClass = `${responsivePrimaryActionClass} hover:bg-primary motion-reduce:hover:bg-primary-hover`;
const staticGlassActionClass = "transition-none";
const overflowMenuClass =
  "detail-overflow-menu border-border bg-popover text-popover-foreground fixed z-50 max-h-[calc(100vh-1rem)] w-max max-w-[calc(100vw-2rem)] min-w-0 overflow-y-auto rounded-md border p-1 shadow-md";

function visibleOverflowItems(menu: HTMLElement | null): HTMLButtonElement[] {
  if (!menu) return [];
  return Array.from(
    menu.querySelectorAll<HTMLButtonElement>(
      '[role="menuitem"]:not(:disabled), [role="radio"][tabindex="0"]:not(:disabled)',
    ),
  ).filter(
    (item) => item.getClientRects().length > 0 && getComputedStyle(item).visibility === "visible",
  );
}

function DetailOverflowSeparator() {
  return <div role="separator" className="bg-border -mx-1 my-1 h-px" />;
}

/** Renders the non-empty groups with a separator between each. */
function DetailOverflowGroups({ groups }: { groups: ReactNode[][] }) {
  return groups
    .map((group) => group.filter(Boolean))
    .filter((group) => group.length > 0)
    .map((group, index) => (
      <Fragment key={index}>
        {index > 0 && <DetailOverflowSeparator />}
        {group}
      </Fragment>
    ));
}

function DetailOverflowMenuItem({
  className,
  closeMenu,
  onAction,
  ...props
}: Omit<ComponentProps<"button">, "onClick"> & {
  /** Omitted by items that keep the menu open, such as Manage. */
  closeMenu?: () => void;
  onAction?: () => void;
}) {
  return (
    <button
      {...props}
      type="button"
      role="menuitem"
      className={`focus:bg-accent focus:text-accent-foreground hover:bg-accent hover:text-accent-foreground [&_svg:not([class*='text-'])]:text-muted-foreground relative flex w-full cursor-pointer items-center gap-2 rounded-sm px-2 py-1.5 text-start text-sm outline-hidden select-none disabled:pointer-events-none disabled:opacity-50 [&_svg]:pointer-events-none [&_svg]:shrink-0 [&_svg:not([class*='size-'])]:size-4 ${className ?? ""}`}
      onClick={() => {
        closeMenu?.();
        onAction?.();
      }}
    />
  );
}

/** Drawn like the Play pill in each of its states: enabled, disabled, or in flight. */
function PrimaryActionButton({ action }: { action: ActionBarPrimaryAction }) {
  const anchor = useRef<HTMLDivElement>(null);
  const [side, setSide] = useState<"top" | "bottom">("bottom");
  const inert = Boolean(action.disabled || action.pending);
  const variant = action.variant ?? "default";
  const Icon = action.pending ? Loader2 : action.icon;
  const interactiveClass = inert
    ? ""
    : `${variant === "default" ? responsivePlayActionClass : responsivePrimaryActionClass} cursor-pointer shadow-md`;

  const primary = (
    <Button
      variant={variant}
      onClick={action.onClick}
      disabled={inert}
      aria-busy={action.pending || undefined}
      className={cn(
        "relative h-11 gap-2.5 overflow-hidden rounded-full px-8 text-[0.9375rem] font-bold tracking-wide",
        action.alternative ? "rounded-e-none px-5" : interactiveClass,
      )}
    >
      {Icon && (
        <Icon
          aria-hidden="true"
          className={`size-[18px] ${action.pending ? "animate-spin" : ""}`}
        />
      )}
      {action.label}
    </Button>
  );
  const alternative = action.alternative;
  if (!alternative) return primary;
  return (
    <Popover
      open={alternative.open}
      onOpenChange={(open) => {
        if (open && anchor.current) {
          // Choose once, before the loader is replaced by the version fields.
          const { top, bottom } = anchor.current.getBoundingClientRect();
          const below = window.innerHeight - bottom;
          setSide(below < alternative.preferredHeight + 20 && top > below ? "top" : "bottom");
        }
        alternative.onOpenChange(open);
      }}
    >
      <PopoverAnchor asChild>
        <div ref={anchor} className="inline-flex max-w-full rounded-full shadow-md">
          {primary}
          <PopoverTrigger asChild>
            <Button
              variant={variant}
              className="border-primary-foreground/30 h-11 w-11 rounded-s-none rounded-e-full border-s"
              disabled={inert && !alternative.open}
              aria-label={alternative.label}
              title={alternative.label}
            >
              <ChevronDown
                aria-hidden="true"
                className={alternative.open ? "rotate-180" : undefined}
              />
            </Button>
          </PopoverTrigger>
        </div>
      </PopoverAnchor>
      <PopoverContent
        aria-label={alternative.label}
        collisionPadding={12}
        side={side}
        // In a short viewport keep the trigger end of the form visible
        // while the extra fields extend toward the top of the screen.
        className="group/versions w-[min(22rem,calc(100vw-1.5rem))] overscroll-contain shadow-xl data-[side=top]:flex data-[side=top]:flex-col-reverse"
      >
        {alternative.content}
      </PopoverContent>
    </Popover>
  );
}

/** The Watch Together group in the overflow menu. */
export interface ActionBarWatchTogether {
  onStartParty: () => void;
  /** Present when this browser is in a live room. */
  liveRoom?: { code: string; stage?: boolean; onSuggest: () => void; onPlay?: () => void };
}

/**
 * Takes the Play pill's place on a title that cannot be played here, such as
 * one not in the library yet. A state the viewer cannot act on ("Requested",
 * "In the library") is a disabled primary action rather than a badge.
 */
export interface ActionBarPrimaryAction {
  alternative?: {
    label: string;
    open: boolean;
    preferredHeight: number;
    onOpenChange: (open: boolean) => void;
    content: ReactNode;
  };
  label: string;
  icon?: LucideIcon;
  onClick?: () => void;
  /** Shows a spinner and blocks the action while it is in flight. */
  pending?: boolean;
  disabled?: boolean;
  /** Defaults to the Play pill's styling. */
  variant?: "default" | "glass";
}

/** A labelled glass pill after the primary action. */
export interface ActionBarSecondaryAction {
  /** Stable key, since a toggle's label changes with its state. */
  id: string;
  label: string;
  icon?: LucideIcon;
  onClick: () => void;
  pending?: boolean;
  /** Set on a toggle, such as following a title. */
  pressed?: boolean;
}

/** An external page for the title, such as IMDb or TMDB. */
export interface ActionBarLink {
  label: string;
  href: string;
}

export interface ActionBarProps {
  compactMobile?: boolean;
  contentId?: string;
  canAddToCollection?: boolean;
  /** The item's title, named by Add to collection. */
  itemTitle?: string;
  watchTogether?: ActionBarWatchTogether;
  /** Replaces the Play action. */
  primaryAction?: ActionBarPrimaryAction;
  secondaryActions?: ActionBarSecondaryAction[];
  links?: ActionBarLink[];
  playHref?: string;
  playLabel?: string;
  playProgress?: number;
  restartHref?: string;
  /** Mark Unwatched in the More menu for a partly watched movie or episode. */
  onMarkUnwatched?: () => void;
  resumePositionSeconds?: number;
  resumeDurationSeconds?: number;
  resumeResolution?: string;
  resumeHdr?: boolean;
  effectiveVersionResolution?: string;
  effectiveVersionHdr?: boolean;
  watchedLabel?: string;
  isWatched?: boolean;
  onToggleWatched?: () => void;
  isUpdatingWatched?: boolean;
  onToggleFavorite?: () => void;
  isFavorite?: boolean;
  onToggleWatchlist?: () => void;
  inWatchlist?: boolean;
  /** Marks or clears Not interested; movies and series only. */
  onToggleNotInterested?: () => void;
  notInterested?: boolean;
  /** Opens "Allow for…" for the household's limited profiles; primary profile only. */
  onAllowForProfiles?: () => void;
  /** The menu label for onAllowForProfiles, e.g. "Allowed for Emma". */
  allowForLabel?: string;
  onRefresh?: (mode: RefreshItemMetadataMode) => void;
  isRefreshing?: boolean;
  /** Re-detects local markers; without redetectKind the admin picks intro, credits, or both. */
  onRedetectMarkers?: (kind: RedetectMarkersKind) => void;
  /**
   * Re-detects this one kind directly, without the picker: credits for a movie,
   * which has no intro, or intro for an episode on a server without redetect-markers.
   */
  redetectKind?: "intro" | "credits";
  isRedetectingMarkers?: boolean;
  onEditMetadata?: () => void;
  onMatchItem?: () => void;
  onSplitItem?: () => void;
  onArrangeSeries?: () => void;
  onShowMediaInfo?: () => void;
  /**
   * Library item type for playback history and issue reports. Set it even
   * when the viewer cannot report issues.
   */
  reportKind?: IssueTargetKind;
  /** What the report dialog names as being reported. */
  reportSubject?: IssueTarget;
  isAdmin?: boolean;
  canCurateMetadata?: boolean;
  /** Enables the "Edit Markers" action (playable items only: movies/episodes). */
  canEditMarkers?: boolean;
  /** Enables the admin "Seek Previews" action; the server must offer seek previews. */
  canManageTrickplay?: boolean;
  versions?: FileVersion[];
  playbackVariants?: PlaybackVariant[];
  selectedVersion?: FileVersion | null;
  /** The file Start Over plays: the first part of selectedVersion's presentation. */
  restartVersion?: FileVersion | null;
  /** The viewer chose selectedVersion rather than playing the default version. */
  versionPicked?: boolean;
  onSelectVersion?: (version: FileVersion | null) => void;
  onSelectEdition?: (key: string) => void;
  onDownload?: () => void;
  onSearchSubtitles?: () => void;
  /** Opens the season picker to request seasons the library is missing. */
  onRequestSeasons?: () => void;
  /** Shuffles this series' or season's episodes. */
  onShuffle?: () => void;
  rating?: number | null;
  onRatingChange?: (rating: number | null) => void;
  qualityPreference?: string | null;
  audioSelectionMode?: "auto" | "explicit";
  explicitAudioTrackIndex?: number | null;
  onSelectAudioTrack?: (trackIndex: number) => void;
  onResetAudioSelection?: () => void;
  prePlaySubtitleMode?: "auto" | "off" | "explicit";
  explicitSubtitleSelection?: PrePlaySubtitleSelection | null;
  onSelectSubtitle?: (selection: PrePlaySubtitleSelection) => void;
  onSelectSubtitleOff?: () => void;
  onResetSubtitleSelection?: () => void;
  preferredSubtitleLanguage?: string | null;
  preferredSubtitleTrackSignature?: PlayerSubtitleTrackSignature | null;
  subtitleMode?: SubtitleMode;
  showForcedSubtitles?: boolean;
}

/**
 * Start Over can play another file than the one the pickers describe (part 1
 * of a later part's presentation). Audio indexes belong to the picked file, so
 * the server resolves the saved audio preference instead. A manual subtitle
 * pick still matches by language, source and flags, but loses the picked
 * file's track index, sidecar path and downloaded subtitle.
 */
function withoutFileSpecificPicks<
  T extends { audioTrackIndex?: number; prePlaySubtitleSelection: PrePlaySubtitleSelection | null },
>(input: T): T {
  const selection = input.prePlaySubtitleSelection;
  return {
    ...input,
    audioTrackIndex: undefined,
    prePlaySubtitleSelection: selection && {
      ...selection,
      track_index: undefined,
      external_subtitle_path: undefined,
      downloaded_subtitle_id: undefined,
    },
  };
}

export default function ActionBar({
  compactMobile = false,
  contentId,
  canAddToCollection = true,
  itemTitle,
  watchTogether,
  primaryAction,
  secondaryActions,
  links,
  playHref,
  playLabel: playLabelProp,
  playProgress,
  restartHref,
  onMarkUnwatched,
  resumePositionSeconds,
  resumeDurationSeconds,
  watchedLabel,
  isWatched,
  onToggleWatched,
  isUpdatingWatched = false,
  onToggleFavorite,
  isFavorite = false,
  onToggleWatchlist,
  inWatchlist = false,
  onToggleNotInterested,
  notInterested = false,
  onAllowForProfiles,
  allowForLabel: allowForLabelProp,
  onRefresh,
  isRefreshing = false,
  onRedetectMarkers,
  redetectKind,
  isRedetectingMarkers = false,
  onEditMetadata,
  onMatchItem,
  onSplitItem,
  onArrangeSeries,
  onShowMediaInfo,
  reportKind,
  reportSubject,
  isAdmin = false,
  canCurateMetadata = false,
  canEditMarkers = false,
  canManageTrickplay = false,
  versions,
  playbackVariants,
  selectedVersion,
  restartVersion,
  versionPicked = false,
  onSelectVersion,
  onSelectEdition,
  onDownload,
  onSearchSubtitles,
  onRequestSeasons,
  onShuffle,
  rating,
  onRatingChange,
  audioSelectionMode = "auto",
  explicitAudioTrackIndex = null,
  onSelectAudioTrack,
  onResetAudioSelection,
  prePlaySubtitleMode = "auto",
  explicitSubtitleSelection = null,
  onSelectSubtitle,
  onSelectSubtitleOff,
  onResetSubtitleSelection,
  preferredSubtitleLanguage,
  preferredSubtitleTrackSignature,
  subtitleMode,
  showForcedSubtitles,
}: ActionBarProps) {
  const t = useT();
  const resumeLabel = t("web.detail.actions.resume");
  const playLabel = playLabelProp ?? t("web.detail.actions.play");
  const allowForLabel = allowForLabelProp ?? t("web.detail.actions.allowFor");
  const navigate = useNavigate();
  const location = useLocation();
  const playbackController = useWatchPlaybackController();
  const queryClient = useQueryClient();
  const [playChoiceOpen, setPlayChoiceOpen] = useState(false);
  const suspended = useContext(DialogPortalsSuspended);
  const [overflowRequested, setOverflowOpen] = useState(false);
  // The admin and curation actions open in a second menu beside this one.
  const [manageRequested, setManageOpen] = useState(false);
  if (suspended && (overflowRequested || manageRequested)) {
    setOverflowOpen(false);
    setManageOpen(false);
  }
  const overflowOpen = !suspended && overflowRequested;
  const manageOpen = overflowOpen && manageRequested;
  const [managePosition, setManagePosition] = useState<{ left: number; top: number } | null>(null);
  const manageMenuId = useId();
  const manageTriggerRef = useRef<HTMLButtonElement>(null);
  const manageMenuRef = useRef<HTMLDivElement>(null);
  const focusManageOnOpenRef = useRef(false);
  const overflowMenuId = useId();
  const [overflowPosition, setOverflowPosition] = useState<{ left: number; top: number } | null>(
    null,
  );
  const overflowTriggerRef = useRef<HTMLButtonElement>(null);
  const overflowMenuRef = useRef<HTMLDivElement>(null);
  const scrollFrameRef = useRef<number | null>(null);
  const typeaheadRef = useRef<{ query: string; at: number }>({ query: "", at: 0 });
  const [refreshDialogOpen, setRefreshDialogOpen] = useState(false);
  const [redetectDialogOpen, setRedetectDialogOpen] = useState(false);
  const [addToCollectionOpen, setAddToCollectionOpen] = useState(false);
  const [markerEditorOpen, setMarkerEditorOpen] = useState(false);
  const [trickplayOpen, setTrickplayOpen] = useState(false);
  const showTrickplay = isAdmin && canManageTrickplay && !!contentId;
  const showMarkerEditor = canEditMarkers && !!contentId;
  const hasMultipleVersions = (playbackVariants?.length ?? 0) > 1 || (versions?.length ?? 0) > 1;
  const reportable = Boolean(reportKind && contentId);
  const issueStatus = useIssueStatus({ enabled: reportable });
  const canReport = reportable && canReportIssues(issueStatus.data);
  const [reportOpen, setReportOpen] = useState(false);
  const showPlayChoiceDialog =
    !hasMultipleVersions && playLabel === resumeLabel && !!playHref && !!restartHref;
  const displayedPlayLabel = showPlayChoiceDialog ? t("web.detail.actions.play") : playLabel;
  const playText =
    compactMobile && reportKind !== "series" ? (
      <>
        <span className="detail-full-label">{displayedPlayLabel}</span>
        <span className="detail-short-label">
          {displayedPlayLabel === resumeLabel ? resumeLabel : t("web.detail.actions.play")}
        </span>
      </>
    ) : (
      displayedPlayLabel
    );

  // A thin bar in the pill's bottom padding, under the label, so the label
  // stays on the solid accent. The fill is the label color (it reads wherever
  // the label does); the faint track keeps 3:1 against it on every accent. A
  // play pill showing the bar grows with its text (playSizeClass), so a larger
  // font never pushes the label into the bar. In forced colors the track is a
  // hollow outline and the fill solid, both ButtonText, which always contrasts
  // with the button face.
  const progressBar =
    playProgress != null && playProgress > 0 && playProgress < 100 ? (
      <span
        data-resume-progress
        className="bg-primary-foreground/10 absolute inset-x-4 bottom-1.5 h-[3px] rounded-full forced-colors:bg-transparent forced-colors:outline forced-colors:outline-[ButtonText]"
      >
        <span
          className="bg-primary-foreground absolute inset-y-0 start-0 min-w-1 rounded-full forced-colors:bg-[ButtonText]"
          style={{ width: `${playProgress}%` }}
        />
      </span>
    ) : null;

  // 44px at normal size either way; with the bar, the pill grows with its text.
  const playSizeClass = progressBar ? "h-auto min-h-11 py-2.5" : "h-11";

  const openPlayChoiceDialog = () => setPlayChoiceOpen(true);
  const currentHref = useMemo(
    () => `${location.pathname}${location.search}`,
    [location.pathname, location.search],
  );
  const buildPrePlayStartInput = useCallback(
    (base: {
      contentId: string;
      fileId?: number;
      libraryId?: number;
      restart?: boolean;
      returnHref?: string;
    }) => ({
      ...base,
      audioTrackIndex:
        audioSelectionMode === "explicit" &&
        explicitAudioTrackIndex != null &&
        explicitAudioTrackIndex >= 0
          ? explicitAudioTrackIndex
          : undefined,
      prePlaySubtitleMode,
      prePlaySubtitleSelection:
        prePlaySubtitleMode === "explicit" ? explicitSubtitleSelection : null,
      versionPicked,
    }),
    [
      audioSelectionMode,
      explicitAudioTrackIndex,
      explicitSubtitleSelection,
      prePlaySubtitleMode,
      versionPicked,
    ],
  );
  const startPlaybackFromHref = useCallback(
    (href: string, restartOverride?: boolean) => {
      const parsed = parseWatchHref(href);
      if (!parsed) {
        navigate(href);
        return;
      }

      const restart = restartOverride ?? parsed.restart;
      const file = restart ? (restartVersion ?? selectedVersion) : selectedVersion;
      const input = buildPrePlayStartInput({
        contentId: parsed.contentId,
        fileId: file?.file_id ?? parsed.fileId,
        libraryId: parsed.libraryId,
        restart,
        returnHref: currentHref,
      });
      playbackController.startPlayback(
        file && file.file_id !== selectedVersion?.file_id ? withoutFileSpecificPicks(input) : input,
        "viewer",
      );
    },
    [
      buildPrePlayStartInput,
      currentHref,
      navigate,
      playbackController,
      restartVersion,
      selectedVersion,
    ],
  );
  // Prefetch the watch detail payload and player chunk when the viewer reaches
  // for Play, so the click can open the player and dispatch
  // POST /api/v2/playback/start without waiting on either round trip. Doing it
  // on intent keeps browsing and cold Home from downloading player code
  // speculatively; under Save-Data or on 2G only a press prefetches.
  const prefetchPlayback = useCallback(() => {
    const parsed = playHref ? parseWatchHref(playHref) : null;
    if (!parsed) return Promise.resolve();
    const targetFileId = selectedVersion?.file_id ?? parsed.fileId;
    return Promise.all([
      import("@/player/components/WatchPage").catch(() => undefined),
      queryClient.prefetchQuery({
        queryKey: itemKeys.watchDetail(parsed.contentId, targetFileId, parsed.libraryId),
        queryFn: () => fetchWatchDetail(parsed.contentId, targetFileId, parsed.libraryId),
        staleTime: 15_000,
      }),
    ]);
  }, [playHref, queryClient, selectedVersion?.file_id]);
  const playIntentHandlers = useIntentPrefetch(playHref ?? null, prefetchPlayback, "intent");

  const handleResumePlayback = () => {
    if (!playHref) return;
    setPlayChoiceOpen(false);
    startPlaybackFromHref(playHref, false);
  };
  const handleRestartPlayback = () => {
    if (!restartHref) return;
    setPlayChoiceOpen(false);
    startPlaybackFromHref(restartHref, true);
  };
  const handleRefreshConfirm = (mode: RefreshItemMetadataMode) => {
    setRefreshDialogOpen(false);
    onRefresh?.(mode);
  };
  const handleRedetectConfirm = (kind: RedetectMarkersKind) => {
    setRedetectDialogOpen(false);
    onRedetectMarkers?.(kind);
  };
  const closeOverflowMenu = useCallback(() => setOverflowOpen(false), []);
  const toggleOverflowMenu = useCallback(() => {
    setOverflowPosition(null);
    setManageOpen(false);
    setOverflowOpen((open) => !open);
  }, []);
  /** Pointer hover opens Manage in place; the keyboard and clicks also move focus into it. */
  const openManageMenu = useCallback(
    (focusFirst: boolean) => {
      if (manageOpen) {
        if (focusFirst) {
          visibleOverflowItems(manageMenuRef.current)[0]?.focus({ preventScroll: true });
        }
        return;
      }
      focusManageOnOpenRef.current = focusFirst;
      setManagePosition(null);
      setManageOpen(true);
    },
    [manageOpen],
  );
  const closeManageMenu = useCallback((returnFocus: boolean) => {
    setManageOpen(false);
    if (returnFocus) manageTriggerRef.current?.focus({ preventScroll: true });
  }, []);
  const positionOverflowMenu = useCallback(() => {
    const trigger = overflowTriggerRef.current;
    const menu = overflowMenuRef.current;
    if (!trigger || !menu) return;

    const viewportPadding = 8;
    const gap = 8;
    const triggerRect = trigger.getBoundingClientRect();
    const menuRect = menu.getBoundingClientRect();
    const spaceBelow = window.innerHeight - triggerRect.bottom - viewportPadding;
    const top =
      spaceBelow >= menuRect.height + gap
        ? triggerRect.bottom + gap
        : Math.max(viewportPadding, triggerRect.top - menuRect.height - gap);
    const left = Math.min(
      window.innerWidth - menuRect.width - viewportPadding,
      Math.max(viewportPadding, triggerRect.right - menuRect.width),
    );
    setOverflowPosition({ left, top });
  }, []);
  const positionManageMenu = useCallback(() => {
    const main = overflowMenuRef.current;
    const trigger = manageTriggerRef.current;
    const menu = manageMenuRef.current;
    if (!main || !trigger || !menu) return;

    const viewportPadding = 8;
    const gap = 4;
    const mainRect = main.getBoundingClientRect();
    const triggerRect = trigger.getBoundingClientRect();
    const menuRect = menu.getBoundingClientRect();
    const clampTop = (top: number) =>
      Math.min(
        window.innerHeight - menuRect.height - viewportPadding,
        Math.max(viewportPadding, top),
      );
    // Line the first item up with Manage: the menu's border and padding sit above it.
    const besideTop = clampTop(triggerRect.top - 5);
    // Beside the main menu on its end side (right, or left in a right-to-left
    // layout), else the other side.
    const rtl = isRightToLeft(main);
    const right = mainRect.right + gap;
    const left = mainRect.left - gap - menuRect.width;
    const sides = [
      { left: right, fits: right + menuRect.width <= window.innerWidth - viewportPadding },
      { left, fits: left >= viewportPadding },
    ];
    if (rtl) sides.reverse();
    const beside = sides.find((side) => side.fits);
    if (beside) {
      setManagePosition({ left: beside.left, top: besideTop });
    } else {
      // No room beside it on a narrow screen: cascade over the main menu, under
      // Manage, stepped in from its start edge.
      const cascade = rtl ? mainRect.right - 24 - menuRect.width : mainRect.left + 24;
      setManagePosition({
        left: Math.min(
          window.innerWidth - menuRect.width - viewportPadding,
          Math.max(viewportPadding, cascade),
        ),
        top: clampTop(triggerRect.bottom),
      });
    }
  }, []);

  useLayoutEffect(() => {
    if (!overflowOpen) return;

    const triggerElement = overflowTriggerRef.current;
    positionOverflowMenu();

    window.addEventListener("resize", positionOverflowMenu);
    return () => {
      window.removeEventListener("resize", positionOverflowMenu);
      // However the menu closed — Escape, activating an item, an outside click
      // — focus must come back to the trigger instead of being dropped on
      // <body> when the portal unmounts.
      const active = document.activeElement;
      if (active && active !== document.body) return;
      triggerElement?.focus({ preventScroll: true });
    };
  }, [overflowOpen, positionOverflowMenu]);

  // The portal starts hidden until its position is measured. Focus only once
  // it is painted, and skip actions hidden by the responsive layout.
  const overflowPositioned = overflowPosition !== null;
  useLayoutEffect(() => {
    if (!overflowOpen || !overflowPositioned) return;
    visibleOverflowItems(overflowMenuRef.current)[0]?.focus({ preventScroll: true });
  }, [overflowOpen, overflowPositioned]);

  // Manage follows the main menu as it is placed, resized, or scrolled.
  useLayoutEffect(() => {
    if (overflowOpen && manageOpen) positionManageMenu();
  }, [manageOpen, overflowOpen, overflowPosition, positionManageMenu]);
  const managePositioned = managePosition !== null;
  useLayoutEffect(() => {
    if (!manageOpen || !managePositioned || !focusManageOnOpenRef.current) return;
    focusManageOnOpenRef.current = false;
    visibleOverflowItems(manageMenuRef.current)[0]?.focus({ preventScroll: true });
  }, [manageOpen, managePositioned]);

  useEffect(() => {
    if (!overflowOpen) return;

    const isInsideMenus = (target: Node) =>
      Boolean(
        overflowMenuRef.current?.contains(target) ||
        manageMenuRef.current?.contains(target) ||
        overflowTriggerRef.current?.contains(target),
      );
    const handlePointerDown = (event: PointerEvent) => {
      if (!isInsideMenus(event.target as Node)) closeOverflowMenu();
    };
    const handleKeyDown = (event: globalThis.KeyboardEvent) => {
      if (event.key !== "Escape") return;
      event.preventDefault();
      if (manageOpen) {
        closeManageMenu(true);
        return;
      }
      closeOverflowMenu();
      overflowTriggerRef.current?.focus({ preventScroll: true });
    };
    const handleFocusIn = (event: FocusEvent) => {
      if (!isInsideMenus(event.target as Node)) closeOverflowMenu();
    };
    // Stay anchored to the trigger while the page scrolls rather than
    // dismissing on every wheel nudge. One measurement per frame at most.
    const handleScroll = (event: Event) => {
      const target = event.target;
      if (target instanceof Node && isInsideMenus(target)) {
        // Scrolling the main menu moves Manage's trigger. Placing the main menu
        // again places Manage after it.
        const movesManageTrigger = manageOpen && overflowMenuRef.current?.contains(target);
        if (!movesManageTrigger) return;
      }
      if (scrollFrameRef.current !== null) return;
      scrollFrameRef.current = requestAnimationFrame(() => {
        scrollFrameRef.current = null;
        positionOverflowMenu();
      });
    };

    document.addEventListener("pointerdown", handlePointerDown, true);
    document.addEventListener("keydown", handleKeyDown);
    document.addEventListener("focusin", handleFocusIn);
    window.addEventListener("scroll", handleScroll, true);
    return () => {
      document.removeEventListener("pointerdown", handlePointerDown, true);
      document.removeEventListener("keydown", handleKeyDown);
      document.removeEventListener("focusin", handleFocusIn);
      window.removeEventListener("scroll", handleScroll, true);
      if (scrollFrameRef.current !== null) {
        cancelAnimationFrame(scrollFrameRef.current);
        scrollFrameRef.current = null;
      }
    };
  }, [closeManageMenu, closeOverflowMenu, manageOpen, overflowOpen, positionOverflowMenu]);
  const handleOverflowKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    // The submenu opens toward the end side, so its keys follow the direction.
    const key = readingArrowKey(event);
    if (key === "ArrowRight" && event.target === manageTriggerRef.current) {
      event.preventDefault();
      openManageMenu(true);
      return;
    }
    if (key === "ArrowLeft" && event.currentTarget === manageMenuRef.current) {
      event.preventDefault();
      closeManageMenu(true);
      return;
    }
    const isNavigationKey = ["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key);
    // Printable single characters jump to the next item whose label starts with
    // what has been typed, the way the menu behaved before.
    const isTypeahead =
      !isNavigationKey &&
      event.key.length === 1 &&
      !event.ctrlKey &&
      !event.metaKey &&
      !event.altKey &&
      event.key !== " ";
    if (!isNavigationKey && !isTypeahead) return;

    const items = visibleOverflowItems(event.currentTarget);
    if (items.length === 0) return;

    event.preventDefault();
    const currentIndex = items.indexOf(document.activeElement as HTMLButtonElement);

    if (isTypeahead) {
      const now = Date.now();
      const typeahead = typeaheadRef.current;
      typeahead.query = now - typeahead.at > 1000 ? event.key : typeahead.query + event.key;
      typeahead.at = now;
      const query = typeahead.query.toLowerCase();
      // A repeated single character cycles through the items starting with it.
      const startIndex = query.length === 1 ? currentIndex + 1 : Math.max(currentIndex, 0);
      const match = items
        .map((_, offset) => items[(startIndex + offset) % items.length])
        .find((item) => (item?.textContent ?? "").trim().toLowerCase().startsWith(query));
      match?.focus({ preventScroll: true });
      return;
    }

    let nextIndex: number;
    if (event.key === "Home") {
      nextIndex = 0;
    } else if (event.key === "End") {
      nextIndex = items.length - 1;
    } else if (event.key === "ArrowUp") {
      nextIndex = currentIndex <= 0 ? items.length - 1 : currentIndex - 1;
    } else {
      nextIndex = currentIndex < 0 || currentIndex === items.length - 1 ? 0 : currentIndex + 1;
    }
    items[nextIndex]?.focus({ preventScroll: true });
  };
  // With one version, Play already asks whether to resume or start over.
  const showRestartInMenu = Boolean(restartHref) && !showPlayChoiceDialog;
  const playbackItems = [
    onShuffle && (
      <DetailOverflowMenuItem key="shuffle" closeMenu={closeOverflowMenu} onAction={onShuffle}>
        <Shuffle className="size-4" />
        {t("web.detail.actions.shuffle")}
      </DetailOverflowMenuItem>
    ),
    showRestartInMenu && (
      <DetailOverflowMenuItem
        key="restart"
        closeMenu={closeOverflowMenu}
        onAction={handleRestartPlayback}
      >
        <RotateCcw className="size-4" />
        {t("web.detail.actions.playFromBeginning")}
      </DetailOverflowMenuItem>
    ),
    onMarkUnwatched && (
      <DetailOverflowMenuItem
        key="markUnwatched"
        closeMenu={closeOverflowMenu}
        onAction={onMarkUnwatched}
      >
        <Eye className="size-4" />
        {t("web.detail.actions.markUnwatched")}
      </DetailOverflowMenuItem>
    ),
  ];
  const libraryItems = [
    onToggleWatchlist && (
      <DetailOverflowMenuItem
        key="watchlist"
        closeMenu={closeOverflowMenu}
        onAction={onToggleWatchlist}
      >
        {inWatchlist ? <Check className="size-4" /> : <Plus className="size-4" />}
        {inWatchlist
          ? t("web.detail.actions.removeFromWatchlist")
          : t("web.detail.actions.addToWatchlist")}
      </DetailOverflowMenuItem>
    ),
    contentId && canAddToCollection && (
      <DetailOverflowMenuItem
        key="collection"
        closeMenu={closeOverflowMenu}
        onAction={() => setAddToCollectionOpen(true)}
      >
        <FolderPlus className="size-4" />
        {t("web.detail.actions.addToCollection")}
      </DetailOverflowMenuItem>
    ),
    onDownload && (
      <DetailOverflowMenuItem key="download" closeMenu={closeOverflowMenu} onAction={onDownload}>
        <Download className="size-4" />
        {t("web.detail.actions.download")}
      </DetailOverflowMenuItem>
    ),
    onRequestSeasons && (
      <DetailOverflowMenuItem
        key="request-seasons"
        closeMenu={closeOverflowMenu}
        onAction={onRequestSeasons}
      >
        <Inbox className="size-4" />
        {t("web.detail.actions.requestSeasons")}
      </DetailOverflowMenuItem>
    ),
    onToggleNotInterested && (
      <DetailOverflowMenuItem
        key="not-interested"
        closeMenu={closeOverflowMenu}
        onAction={onToggleNotInterested}
      >
        <ThumbsDown className={cn("size-4", notInterested && "fill-current")} />
        {notInterested
          ? t("web.detail.actions.showInRecommendations")
          : t("web.detail.actions.notInterested")}
      </DetailOverflowMenuItem>
    ),
    onAllowForProfiles && (
      <DetailOverflowMenuItem
        key="allow-for-profiles"
        closeMenu={closeOverflowMenu}
        onAction={onAllowForProfiles}
      >
        <ShieldCheck className="size-4" />
        {allowForLabel}
      </DetailOverflowMenuItem>
    ),
  ];
  const partyItems = watchTogether
    ? [
        <DetailOverflowMenuItem
          key="start-party"
          closeMenu={closeOverflowMenu}
          onAction={watchTogether.onStartParty}
        >
          <UsersRound className="size-4" />
          {t("web.detail.actions.startWatchParty")}
        </DetailOverflowMenuItem>,
        watchTogether.liveRoom && (
          <DetailOverflowMenuItem
            key="suggest-party"
            closeMenu={closeOverflowMenu}
            onAction={watchTogether.liveRoom.onSuggest}
          >
            <Hand className="size-4" />
            {t("web.detail.actions.suggestToRoom", { code: watchTogether.liveRoom.code })}
          </DetailOverflowMenuItem>
        ),
        watchTogether.liveRoom?.onPlay && (
          <DetailOverflowMenuItem
            key="play-party"
            closeMenu={closeOverflowMenu}
            onAction={watchTogether.liveRoom.onPlay}
          >
            <Zap className="size-4" />
            {watchTogether.liveRoom.stage
              ? t("web.watchTogether.candidate.stageForRoom")
              : t("web.detail.actions.playInRoom", { code: watchTogether.liveRoom.code })}
          </DetailOverflowMenuItem>
        ),
      ]
    : [];
  const manageGroups = [
    [
      canCurateMetadata && onEditMetadata && (
        <DetailOverflowMenuItem
          key="edit-metadata"
          closeMenu={closeOverflowMenu}
          onAction={onEditMetadata}
        >
          <MediaActionIcon action="editMetadata" />
          {t("web.detail.actions.editMetadata")}
        </DetailOverflowMenuItem>
      ),
      canCurateMetadata && onMatchItem && (
        <DetailOverflowMenuItem key="match" closeMenu={closeOverflowMenu} onAction={onMatchItem}>
          <MediaActionIcon action="matchItem" />
          {t("web.detail.actions.matchItem")}
        </DetailOverflowMenuItem>
      ),
      canCurateMetadata && onRefresh && (
        <DetailOverflowMenuItem
          key="refresh"
          closeMenu={closeOverflowMenu}
          disabled={isRefreshing}
          onAction={() => setRefreshDialogOpen(true)}
        >
          <MediaActionIcon action="refreshMetadata" isPending={isRefreshing} />
          {t("web.detail.actions.refreshMetadata")}
        </DetailOverflowMenuItem>
      ),
    ],
    [
      showMarkerEditor && (
        <DetailOverflowMenuItem
          key="edit-markers"
          closeMenu={closeOverflowMenu}
          onAction={() => setMarkerEditorOpen(true)}
        >
          <Tags className="size-4" />
          {t("web.detail.actions.editMarkers")}
        </DetailOverflowMenuItem>
      ),
      isAdmin && onRedetectMarkers && (
        <DetailOverflowMenuItem
          key="redetect"
          closeMenu={closeOverflowMenu}
          disabled={isRedetectingMarkers}
          onAction={() =>
            redetectKind ? onRedetectMarkers(redetectKind) : setRedetectDialogOpen(true)
          }
        >
          <RefreshCw className={`size-4 ${isRedetectingMarkers ? "animate-spin" : ""}`} />
          {redetectKind === "credits"
            ? t("web.detail.actions.redetectCredits")
            : redetectKind === "intro"
              ? t("web.detail.actions.redetectIntro")
              : t("web.detail.actions.redetectMarkers")}
        </DetailOverflowMenuItem>
      ),
      showTrickplay && (
        <DetailOverflowMenuItem
          key="trickplay"
          closeMenu={closeOverflowMenu}
          onAction={() => setTrickplayOpen(true)}
        >
          <GalleryHorizontal className="size-4" />
          {t("web.detail.actions.seekPreviews")}
        </DetailOverflowMenuItem>
      ),
      canCurateMetadata && onSplitItem && (
        <DetailOverflowMenuItem key="split" closeMenu={closeOverflowMenu} onAction={onSplitItem}>
          <Scissors className="size-4" />
          {t("web.detail.actions.splitVersions")}
        </DetailOverflowMenuItem>
      ),
      canCurateMetadata && onArrangeSeries && (
        <DetailOverflowMenuItem
          key="arrange-series"
          closeMenu={closeOverflowMenu}
          onAction={onArrangeSeries}
        >
          <ListOrdered className="size-4" />
          {t("web.detail.actions.episodeOrder")}
        </DetailOverflowMenuItem>
      ),
    ],
    [
      isAdmin && contentId && (
        <DetailOverflowMenuItem
          key="play-history"
          closeMenu={closeOverflowMenu}
          onAction={() => navigate(buildPlaybackHistoryHref({ contentId, type: reportKind }))}
        >
          <MediaActionIcon action="viewPlayHistory" />
          {t("web.detail.actions.viewPlayHistory")}
        </DetailOverflowMenuItem>
      ),
      isAdmin && reportable && contentId && (
        <DetailOverflowMenuItem
          key="problem-reports"
          closeMenu={closeOverflowMenu}
          onAction={() => navigate(`/admin/issues?content_id=${encodeURIComponent(contentId)}`)}
        >
          <Flag className="size-4" />
          {t("web.issues.actions.viewProblemReports")}
        </DetailOverflowMenuItem>
      ),
    ],
  ];
  const infoItems = [
    onShowMediaInfo && (
      <DetailOverflowMenuItem
        key="media-info"
        closeMenu={closeOverflowMenu}
        onAction={onShowMediaInfo}
      >
        <Info className="size-4" />
        {t("web.detail.mediaInfo.title")}
      </DetailOverflowMenuItem>
    ),
    canReport && (
      <DetailOverflowMenuItem
        key="report-problem"
        closeMenu={closeOverflowMenu}
        onAction={() => setReportOpen(true)}
      >
        <Flag className="size-4" />
        {t("web.detail.actions.reportIssue")}
      </DetailOverflowMenuItem>
    ),
  ];
  const manageItems = manageGroups.flat().filter(Boolean);
  // A single management action sits at the end of the menu instead of behind Manage.
  const hasManagePanel = manageItems.length > 1;
  const mainGroups = [
    playbackItems,
    libraryItems,
    partyItems,
    infoItems,
    hasManagePanel
      ? [
          <DetailOverflowMenuItem
            key="manage"
            ref={manageTriggerRef}
            aria-haspopup="menu"
            aria-expanded={manageOpen}
            aria-controls={manageOpen ? manageMenuId : undefined}
            className="aria-expanded:bg-accent aria-expanded:text-accent-foreground"
            onAction={() => openManageMenu(true)}
          >
            <Wrench className="size-4" />
            {t("web.detail.actions.manage")}
            <ChevronRight className="ms-auto size-4" />
          </DetailOverflowMenuItem>,
        ]
      : manageItems,
  ];
  const hasMainMenuItems = mainGroups.some((group) => group.some(Boolean));
  const hasOverflowMenuItems =
    hasMainMenuItems || (compactMobile && Boolean(onToggleFavorite || onRatingChange));
  // Hovering another item, or moving focus to one, closes Manage again.
  const handleMainMenuPointerOver = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (event.pointerType !== "mouse" || !hasManagePanel) return;
    const item = (event.target as Element).closest('[role="menuitem"]');
    if (item === manageTriggerRef.current) openManageMenu(false);
    else if (item && manageOpen) closeManageMenu(false);
  };
  const handleMainMenuFocus = (event: ReactFocusEvent<HTMLDivElement>) => {
    if (manageOpen && (event.target as Element) !== manageTriggerRef.current) {
      closeManageMenu(false);
    }
  };

  const formattedResumeTime = formatPlaybackTime(resumePositionSeconds ?? 0);
  const percentComplete =
    playProgress != null && Number.isFinite(playProgress)
      ? Math.round(playProgress)
      : resumeDurationSeconds != null && resumeDurationSeconds > 0 && resumePositionSeconds != null
        ? Math.round((resumePositionSeconds / resumeDurationSeconds) * 100)
        : null;
  const dialogDescription = showPlayChoiceDialog
    ? buildPlayChoiceDescription(t, formattedResumeTime, percentComplete)
    : "";

  // When a version is explicitly selected (multi-version), play it directly.
  const handleSelectedVersionPlay = useCallback(
    (restart: boolean) => {
      if (!selectedVersion || !contentId) return;
      playbackController.startPlayback(
        buildPrePlayStartInput({
          contentId,
          fileId: selectedVersion.file_id,
          restart,
          returnHref: currentHref,
        }),
        "viewer",
      );
    },
    [buildPrePlayStartInput, contentId, currentHref, playbackController, selectedVersion],
  );

  // The subtitle control is available even when the selected file has no
  // embedded tracks because downloaded subtitles are loaded on demand.
  const hasStreamControls = Boolean(selectedVersion);

  return (
    <div className="detail-action-bar space-y-2.5" data-compact-mobile={compactMobile || undefined}>
      {/* ── Primary actions ──────────────────────────────────── */}
      <div className="detail-primary-actions flex flex-wrap items-center gap-3">
        {/* ── Play button ────────────────────────────────────── */}
        {primaryAction ? (
          <PrimaryActionButton action={primaryAction} />
        ) : playHref ? (
          showPlayChoiceDialog ? (
            <Button
              {...playIntentHandlers}
              onClick={openPlayChoiceDialog}
              className={`${responsivePlayActionClass} relative ${playSizeClass} cursor-pointer gap-2.5 overflow-hidden rounded-full px-8 text-[0.9375rem] font-bold tracking-wide shadow-md`}
            >
              <Play className="size-[18px] fill-current" />
              {playText}
              {progressBar}
            </Button>
          ) : selectedVersion ? (
            <Button
              {...playIntentHandlers}
              onClick={() => handleSelectedVersionPlay(false)}
              className={`${responsivePlayActionClass} relative ${playSizeClass} cursor-pointer gap-2.5 overflow-hidden rounded-full px-8 text-[0.9375rem] font-bold tracking-wide shadow-md`}
            >
              <Play className="size-[18px] fill-current" />
              {playText}
              {progressBar}
            </Button>
          ) : (
            <Button
              {...playIntentHandlers}
              onClick={() => startPlaybackFromHref(playHref)}
              className={`${responsivePlayActionClass} relative ${playSizeClass} cursor-pointer gap-2.5 overflow-hidden rounded-full px-8 text-[0.9375rem] font-bold tracking-wide shadow-md`}
            >
              <Play className="size-[18px] fill-current" />
              {playText}
              {progressBar}
            </Button>
          )
        ) : (
          <Button
            disabled
            className="h-11 gap-2.5 rounded-full px-8 text-[0.9375rem] font-bold tracking-wide"
          >
            <Play className="size-[18px] fill-current" />
            {playLabel}
          </Button>
        )}

        {secondaryActions?.map((action) => {
          const Icon = action.pending ? Loader2 : action.icon;
          return (
            <Button
              key={action.id}
              variant="glass"
              onClick={action.onClick}
              disabled={action.pending}
              aria-busy={action.pending || undefined}
              aria-pressed={action.pressed}
              className={`${responsivePrimaryActionClass} h-11 rounded-full px-5 text-[0.875rem] font-semibold enabled:cursor-pointer`}
            >
              {Icon && (
                <Icon
                  aria-hidden="true"
                  className={`size-[18px] ${action.pending ? "animate-spin" : ""}`}
                />
              )}
              {action.label}
            </Button>
          );
        })}

        {links?.map((link) => (
          <Button
            key={link.href}
            asChild
            variant="glass"
            className={`${staticGlassActionClass} h-11 cursor-pointer rounded-full px-4 text-[0.8125rem] font-semibold tracking-wide`}
          >
            <a href={link.href} target="_blank" rel="noreferrer">
              {link.label}
              <ExternalLink aria-hidden="true" className="size-3.5 opacity-60" />
            </a>
          </Button>
        ))}

        {/* ── Watched toggle ─────────────────────────────────── */}
        {watchedLabel && onToggleWatched && (
          <Button
            variant="glass"
            onClick={onToggleWatched}
            disabled={isUpdatingWatched}
            className={`${responsivePrimaryActionClass} detail-watched-action h-11 min-w-[161px] rounded-full px-5 text-[0.875rem] font-semibold enabled:cursor-pointer`}
          >
            <Check className="size-[18px]" />
            {compactMobile ? (
              <>
                <span className="detail-full-label">{watchedLabel}</span>
                <span className="detail-short-label">
                  {isWatched
                    ? t("web.detail.actions.markUnwatched")
                    : t("web.detail.actions.markWatched")}
                </span>
              </>
            ) : (
              watchedLabel
            )}
          </Button>
        )}

        {/* ── Icon action buttons ────────────────────────────── */}
        {onToggleFavorite && (
          <Button
            variant="glass"
            size="icon-lg"
            onClick={onToggleFavorite}
            title={
              isFavorite ? t("web.detail.actions.unfavorite") : t("web.detail.actions.favorite")
            }
            aria-label={
              isFavorite
                ? t("web.detail.actions.removeFromFavorites")
                : t("web.detail.actions.addToFavorites")
            }
            className={`${staticGlassActionClass} detail-secondary-action size-11 cursor-pointer rounded-full`}
          >
            <Heart
              className={`size-[18px] transition-colors ${isFavorite ? "fill-current text-red-400" : ""}`}
            />
          </Button>
        )}

        {onRatingChange && (
          <div className="detail-secondary-action">
            <StarRating value={rating ?? null} onChange={onRatingChange} size={18} />
          </div>
        )}

        {hasOverflowMenuItems && (
          <Button
            ref={overflowTriggerRef}
            variant="glass"
            size="icon-lg"
            title={t("web.detail.actions.more")}
            aria-label={t("web.detail.actions.moreActions")}
            aria-haspopup="menu"
            aria-expanded={overflowOpen}
            aria-controls={overflowOpen ? overflowMenuId : undefined}
            className={`${staticGlassActionClass} size-11 cursor-pointer rounded-full`}
            onClick={toggleOverflowMenu}
          >
            <MoreVertical className="size-[18px]" />
          </Button>
        )}
        {hasOverflowMenuItems &&
          overflowOpen &&
          createPortal(
            <div
              id={overflowMenuId}
              ref={overflowMenuRef}
              style={{
                left: overflowPosition?.left ?? 0,
                top: overflowPosition?.top ?? 0,
                visibility: overflowPosition ? "visible" : "hidden",
              }}
              className={overflowMenuClass}
              role="menu"
              onKeyDown={handleOverflowKeyDown}
              onPointerOver={handleMainMenuPointerOver}
              onFocus={handleMainMenuFocus}
            >
              {compactMobile && (
                <div className="detail-mobile-menu-actions">
                  {onToggleFavorite && (
                    <DetailOverflowMenuItem
                      closeMenu={closeOverflowMenu}
                      onAction={onToggleFavorite}
                    >
                      <Heart className="size-4" />
                      {isFavorite
                        ? t("web.detail.actions.removeFromFavorites")
                        : t("web.detail.actions.addToFavorites")}
                    </DetailOverflowMenuItem>
                  )}
                  {onRatingChange && (
                    <div
                      className="px-2 py-2"
                      role="group"
                      aria-label={t("web.detail.actions.yourRating")}
                    >
                      <span className="mb-2 block text-sm">
                        {t("web.detail.actions.yourRating")}
                      </span>
                      {/* ArrowUp/ArrowDown keep moving through the menu; only
                              ArrowLeft/ArrowRight change the rating here. */}
                      <StarRating
                        value={rating ?? null}
                        onChange={onRatingChange}
                        size={18}
                        verticalArrows={false}
                      />
                    </div>
                  )}
                  {hasMainMenuItems && <DetailOverflowSeparator />}
                </div>
              )}
              <DetailOverflowGroups groups={mainGroups} />
            </div>,
            document.body,
          )}
        {hasOverflowMenuItems &&
          overflowOpen &&
          hasManagePanel &&
          manageOpen &&
          createPortal(
            <div
              id={manageMenuId}
              ref={manageMenuRef}
              style={{
                left: managePosition?.left ?? 0,
                top: managePosition?.top ?? 0,
                visibility: managePosition ? "visible" : "hidden",
              }}
              className={overflowMenuClass}
              role="menu"
              aria-label={t("web.detail.actions.manage")}
              onKeyDown={handleOverflowKeyDown}
            >
              <DetailOverflowGroups groups={manageGroups} />
            </div>,
            document.body,
          )}
        {showPlayChoiceDialog && (
          <Dialog open={playChoiceOpen} onOpenChange={setPlayChoiceOpen}>
            <DialogContent className="max-w-xs gap-3 p-5">
              <DialogHeader className="gap-1.5">
                <DialogTitle className="text-base">
                  {t("web.detail.actions.resumeDialogTitle")}
                </DialogTitle>
                <DialogDescription className="text-xs">{dialogDescription}</DialogDescription>
              </DialogHeader>
              <div className="grid gap-2">
                <Button
                  onClick={handleResumePlayback}
                  className="h-9 justify-start gap-2.5 px-3 text-sm"
                >
                  <Play className="size-3.5 fill-current" />
                  {t("web.detail.actions.resumeAt", { time: formattedResumeTime })}
                </Button>
                <Button
                  variant="outline"
                  onClick={handleRestartPlayback}
                  className="h-9 justify-start gap-2.5 px-3 text-sm"
                >
                  <RotateCcw className="size-3.5" />
                  {t("web.detail.actions.playFromBeginning")}
                </Button>
              </div>
            </DialogContent>
          </Dialog>
        )}
        {showMarkerEditor && contentId && (
          <MarkerEditor
            itemId={contentId}
            open={markerEditorOpen}
            onOpenChange={setMarkerEditorOpen}
            versions={versions}
            playbackVariants={playbackVariants}
            defaultFileId={selectedVersion?.file_id}
          />
        )}
        <RefreshMetadataDialog
          open={refreshDialogOpen}
          onOpenChange={setRefreshDialogOpen}
          onConfirm={handleRefreshConfirm}
          isPending={isRefreshing}
        />
        {showTrickplay && contentId && (
          <TrickplayStatusDialog
            open={trickplayOpen}
            onOpenChange={setTrickplayOpen}
            itemId={contentId}
            versions={versions}
          />
        )}
        {isAdmin && onRedetectMarkers && !redetectKind && (
          <RedetectMarkersDialog
            open={redetectDialogOpen}
            onOpenChange={setRedetectDialogOpen}
            onConfirm={handleRedetectConfirm}
            isPending={isRedetectingMarkers}
          />
        )}
        {canReport && contentId && reportKind && (
          <ReportProblemDialog
            open={reportOpen}
            onOpenChange={setReportOpen}
            target={{ kind: reportKind, contentId }}
            subject={reportSubject}
            categories={issueStatus.data?.categories ?? []}
            versions={reportOpen ? reportProblemVersions(versions) : undefined}
            defaultFileId={
              versionPicked && selectedVersion ? String(selectedVersion.file_id) : undefined
            }
          />
        )}
        {contentId && canAddToCollection && (
          <AddToCollectionDialog
            open={addToCollectionOpen}
            onOpenChange={setAddToCollectionOpen}
            mediaItemId={contentId}
            itemTitle={itemTitle}
          />
        )}
      </div>

      {/* ── Stream info controls (second row) ──────────────── */}
      {/* flex-wrap matters: without it this row's min-content width (two or
          three nowrap trigger buttons) inflates the auto-sized hero column
          past narrow viewports, clipping the whole info column. */}
      {hasStreamControls && (
        <div className="detail-stream-actions flex min-w-0 flex-wrap items-center gap-2">
          {versions && hasMultipleVersions && selectedVersion && onSelectVersion && (
            <VersionDropdown
              versions={versions}
              playbackVariants={playbackVariants}
              selectedVersion={selectedVersion}
              onSelectVersion={onSelectVersion}
              onSelectEdition={onSelectEdition}
              versionPicked={versionPicked}
            />
          )}
          {selectedVersion && (selectedVersion.audio_tracks?.length ?? 0) > 0 && (
            <AudioTracksPopover
              version={selectedVersion}
              selectionMode={audioSelectionMode}
              explicitTrackIndex={explicitAudioTrackIndex}
              onSelectTrack={onSelectAudioTrack}
              onResetSelection={onResetAudioSelection}
            />
          )}
          {selectedVersion && (
            <SubtitlesPopover
              version={selectedVersion}
              selectionMode={prePlaySubtitleMode}
              explicitSelection={explicitSubtitleSelection}
              preferredSubtitleLanguage={preferredSubtitleLanguage}
              preferredSubtitleTrackSignature={preferredSubtitleTrackSignature}
              subtitleMode={subtitleMode}
              showForcedSubtitles={showForcedSubtitles}
              activeAudioTrackIndex={
                audioSelectionMode === "explicit" ? explicitAudioTrackIndex : null
              }
              onSelectSubtitle={onSelectSubtitle}
              onSelectSubtitleOff={onSelectSubtitleOff}
              onResetSelection={onResetSubtitleSelection}
              onSearchSubtitles={onSearchSubtitles}
            />
          )}
        </div>
      )}
    </div>
  );
}

function formatPlaybackTime(totalSeconds: number): string {
  const seconds = Math.max(0, Math.floor(totalSeconds));
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const remainingSeconds = seconds % 60;

  if (hours > 0) {
    return numberText(
      `${hours}:${String(minutes).padStart(2, "0")}:${String(remainingSeconds).padStart(2, "0")}`,
    );
  }

  return numberText(`${minutes}:${String(remainingSeconds).padStart(2, "0")}`);
}

function buildPlayChoiceDescription(
  t: Translate,
  formattedResumeTime: string,
  percentComplete: number | null,
): string {
  if (percentComplete != null && percentComplete > 0) {
    return t("web.detail.actions.resumeDescriptionPercent", {
      time: formattedResumeTime,
      percent: percentComplete,
    });
  }

  return t("web.detail.actions.resumeDescription", { time: formattedResumeTime });
}
