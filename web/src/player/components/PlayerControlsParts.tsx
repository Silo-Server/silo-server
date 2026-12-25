import { useRef, type ReactNode } from "react";
import {
  Flag,
  Info,
  MoreHorizontal,
  PictureInPicture2,
  RotateCcw,
  RotateCw,
  Scaling,
  Tags,
} from "lucide-react";
import type { VideoFitMode } from "../types";
import { PlayerMenuSurface } from "./PlayerMenuSurface";
import { formatTime } from "../utils/formatTime";
import { numberText, useT } from "@/i18n";
import { cn } from "@/lib/utils";

/** Decorative separator between values; not text, so not translated. */
const SEPARATOR = "·";
/** Between elapsed time and length, as in "10:00 / 41:42"; not text either. */
const TIME_SEPARATOR = "/";

/* ─────────────────────────────────────────────────────────────────────
   Building blocks of the player controls
   ───────────────────────────────────────────────────────────────────── */

export function TitleBlock({
  title,
  subtitleLabel,
  chapterTitle,
  endsAt,
  times,
}: {
  title?: string;
  subtitleLabel?: string;
  chapterTitle?: string;
  /** "Ends 7:02 PM", while the length is known. */
  endsAt?: string | null;
  /**
   * Elapsed time and, once known, the length: a time line of their own,
   * followed by `endsAt`.
   */
  times?: { elapsed: string; total?: string };
}) {
  // The chapter title is metadata and reads in its own direction.
  const meta = [
    { text: subtitleLabel },
    { text: chapterTitle, isTitle: true },
    { text: times ? null : endsAt },
  ].filter((part): part is { text: string; isTitle?: boolean } => Boolean(part.text));
  return (
    <div className="player-compact-metadata flex min-w-0 flex-1 flex-col gap-1">
      {title ? (
        <div dir="auto" className="hud-title bidi-text truncate" title={title}>
          {title}
        </div>
      ) : null}
      {meta.length > 0 ? (
        <div
          className="hud-meta overflow-hidden"
          title={meta.map((part) => part.text).join(` ${SEPARATOR} `)}
        >
          {meta.map((part, index) => (
            // The first part gives way last: it is cut only when it alone is too long.
            <span
              key={index}
              className={cn(
                "flex min-w-0 items-center gap-2",
                index === 0 && "max-w-full shrink-0",
              )}
            >
              {index > 0 ? <span aria-hidden="true" className="hud-dot" /> : null}
              <span
                dir={part.isTitle ? "auto" : undefined}
                className={cn("truncate", part.isTitle && "bidi-text")}
              >
                {part.text}
              </span>
            </span>
          ))}
        </div>
      ) : null}
      {times ? (
        <div className="hud-meta tabular-nums">
          {/* Clock times read left to right in every language. */}
          <span dir="ltr" className="shrink-0">
            {times.elapsed}
            {times.total ? (
              <>
                {" "}
                {TIME_SEPARATOR} {times.total}
              </>
            ) : null}
          </span>
          {endsAt ? (
            <>
              <span aria-hidden="true" className="hud-dot" />
              <span className="truncate">{endsAt}</span>
            </>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

export function TransportButton({
  label,
  onClick,
  children,
}: {
  label: string;
  onClick?: () => void;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      className="hud-glass-btn hud-transport-btn"
      aria-label={label}
      title={label}
      onClick={onClick}
    >
      {children}
    </button>
  );
}

/** Curved arrow with the skip-seconds number centered in the loop. */
export function SkipGlyph({
  direction,
  seconds,
}: {
  direction: "back" | "forward";
  seconds: number;
}) {
  const Arrow = direction === "back" ? RotateCcw : RotateCw;
  return (
    <span className="hud-skip-glyph" aria-hidden="true">
      <Arrow />
      <span>{numberText(seconds)}</span>
    </span>
  );
}

/** The timeline for a viewer who cannot seek. */
export function PlaybackProgress({
  currentTime,
  duration,
}: {
  currentTime: number;
  duration: number;
}) {
  const t = useT();
  const playedPercent = duration > 0 ? Math.min(100, (currentTime / duration) * 100) : 0;
  return (
    <div className="player-seekbar w-full px-1.5">
      <div
        role="progressbar"
        aria-label={t("web.player.bar.positionLabel")}
        aria-valuemin={0}
        aria-valuemax={duration}
        aria-valuenow={Math.floor(currentTime)}
        aria-valuetext={formatTime(currentTime)}
        className="flex min-h-[2.75rem] items-center"
      >
        <div className="hud-track hud-track-base relative w-full">
          <div
            // eslint-disable-next-line silo/no-physical-direction -- the timeline reads left to right in every language
            className="hud-track-played absolute inset-y-0 left-0 rounded-full"
            style={{ width: `${playedPercent}%` }}
          />
        </div>
      </div>
    </div>
  );
}

interface MoreMenuItemsProps {
  close: () => void;
  pipAvailable: boolean;
  onTogglePiP?: () => void;
  videoFit: VideoFitMode;
  onVideoFitToggle: () => void;
  showPlaybackInfo: boolean;
  /** Absent when the playback info is not offered. */
  onTogglePlaybackInfo?: () => void;
  markerEditAvailable: boolean;
  markerEditActive: boolean;
  onToggleMarkerEdit?: () => void;
  onReportProblem?: () => void;
}

/** The less frequent controls, shared by the desktop More menu and the compact overflow. */
export function MoreMenuItems({
  close,
  pipAvailable,
  onTogglePiP,
  videoFit,
  onVideoFitToggle,
  showPlaybackInfo,
  onTogglePlaybackInfo,
  markerEditAvailable,
  markerEditActive,
  onToggleMarkerEdit,
  onReportProblem,
}: MoreMenuItemsProps) {
  const t = useT();
  return (
    <>
      <OverflowToggle
        icon={<Scaling />}
        label={t("web.player.controls.fillScreen")}
        checked={videoFit === "cover"}
        onClick={onVideoFitToggle}
      />
      {onTogglePlaybackInfo && (
        <OverflowToggle
          icon={<Info />}
          label={t("web.player.controls.playbackInfo")}
          checked={showPlaybackInfo}
          onClick={() => {
            onTogglePlaybackInfo();
            close();
          }}
        />
      )}
      {markerEditAvailable && onToggleMarkerEdit && (
        <OverflowToggle
          icon={<Tags />}
          label={t("web.player.controls.editMarkers")}
          checked={markerEditActive}
          onClick={() => {
            onToggleMarkerEdit();
            close();
          }}
        />
      )}
      {pipAvailable && onTogglePiP && (
        <OverflowAction
          icon={<PictureInPicture2 />}
          label={t("web.player.controls.pictureInPictureItem")}
          onClick={() => {
            onTogglePiP();
            close();
          }}
        />
      )}
      {onReportProblem && (
        <OverflowAction
          icon={<Flag />}
          label={t("web.issues.actions.reportProblem")}
          onClick={() => {
            close();
            onReportProblem();
          }}
        />
      )}
    </>
  );
}

export function MoreMenu({
  open,
  onOpenChange,
  ...items
}: Omit<MoreMenuItemsProps, "close"> & { open: boolean; onOpenChange: (open: boolean) => void }) {
  const t = useT();
  const menuRef = useRef<HTMLDivElement>(null);
  return (
    <div ref={menuRef} className="relative">
      <button
        type="button"
        className="hud-icon-btn"
        aria-label={t("web.player.controls.moreOptions")}
        title={t("web.player.controls.more")}
        aria-expanded={open}
        aria-haspopup="menu"
        onClick={() => onOpenChange(!open)}
      >
        <MoreHorizontal />
      </button>
      {open && (
        <PlayerMenuSurface
          title={t("web.player.controls.more")}
          anchorRef={menuRef}
          className="hud-popover"
          onClose={() => onOpenChange(false)}
        >
          <MoreMenuItems close={() => onOpenChange(false)} {...items} />
        </PlayerMenuSurface>
      )}
    </div>
  );
}

export function OverflowAction({
  icon,
  label,
  onClick,
}: {
  icon: ReactNode;
  label: string;
  onClick: () => void;
}) {
  return (
    <button role="menuitem" type="button" className="hud-item" onClick={onClick}>
      <span aria-hidden="true" className="hud-item-icon">
        {icon}
      </span>
      <span>{label}</span>
    </button>
  );
}

function OverflowToggle({
  icon,
  label,
  checked,
  onClick,
}: {
  icon: ReactNode;
  label: string;
  checked: boolean;
  onClick: () => void;
}) {
  return (
    <button
      role="menuitemcheckbox"
      type="button"
      aria-checked={checked}
      className="hud-item"
      onClick={onClick}
    >
      <span aria-hidden="true" className="hud-item-icon">
        {icon}
      </span>
      <span>{label}</span>
      <span aria-hidden="true" className="hud-switch" />
    </button>
  );
}
