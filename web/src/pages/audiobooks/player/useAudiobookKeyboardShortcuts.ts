import { useMediaSkipHandlers } from "@/player/hooks/useMediaSkipHandlers";
import { useContext, useEffect } from "react";
import { isClickedFocus } from "@/lib/spatialNavigation";
import { WatchPlaybackControllerContext } from "@/playback/watchPlaybackContext";
import type { AudiobookPlayback } from "./useAudiobookPlayback";
import { AUDIOBOOK_RATE_STEP, type AudiobookPrefs } from "./useAudiobookPrefs";

interface AudiobookKeyboardShortcutsOptions {
  playback: AudiobookPlayback;
  prefs: AudiobookPrefs;
  /** Whether the Now Listening full-screen view is open. */
  expanded: boolean;
  onToggleExpanded: () => void;
  onCollapse: () => void;
}

function isField(el: HTMLElement): boolean {
  return ["INPUT", "TEXTAREA", "SELECT"].includes(el.tagName) || el.isContentEditable;
}

/**
 * Global keyboard shortcuts for the audiobook player, active on every route
 * while the player is mounted:
 *
 *   Space/K play-pause · ←/→ skip · ↑/↓ volume · M mute · N/P chapter ·
 *   Shift+. / Shift+, speed · E expand/collapse · Esc collapse
 *
 * Stays inert while a video watch session exists — the video player owns the
 * same keys and the audiobook bar is backgrounded in that case.
 */
export function useAudiobookKeyboardShortcuts({
  playback,
  prefs,
  expanded,
  onToggleExpanded,
  onCollapse,
}: AudiobookKeyboardShortcutsOptions) {
  // Read the watch context leniently: outside the provider (tests) it is
  // simply null rather than an error.
  const watch = useContext(WatchPlaybackControllerContext);
  const videoSessionActive = watch?.state.request != null;

  const { skipBack, skipForward } = prefs;
  const {
    hasFile,
    rate,
    volume,
    muted,
    togglePlay,
    skip,
    setRate,
    setVolume,
    setMuted,
    nextChapter,
    prevChapter,
  } = playback;

  useMediaSkipHandlers(
    !videoSessionActive && hasFile,
    () => skip(-skipBack),
    () => skip(skipForward),
  );

  useEffect(() => {
    if (videoSessionActive || !hasFile) return;

    function handleKeyDown(e: KeyboardEvent) {
      // A focused control (seek bar, volume slider, open menu) that already
      // handled the key wins; so does anything the user is typing into.
      if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey) return;
      const target = e.target as HTMLElement;
      if (isField(target)) return;
      // Space activates a focused button/link; never steal it.
      if (e.key === " " && target.closest("button, a, [role='button'], [role='slider']")) {
        return;
      }

      switch (e.key) {
        case " ":
        case "k":
        case "K":
          e.preventDefault();
          togglePlay();
          break;
        case "m":
        case "M":
          e.preventDefault();
          setMuted(!muted);
          break;
        case "n":
        case "N":
          e.preventDefault();
          nextChapter();
          break;
        case "p":
        case "P":
          e.preventDefault();
          prevChapter();
          break;
        case ">":
          e.preventDefault();
          setRate(rate + AUDIOBOOK_RATE_STEP);
          break;
        case "<":
          e.preventDefault();
          setRate(rate - AUDIOBOOK_RATE_STEP);
          break;
        case "e":
        case "E":
          e.preventDefault();
          onToggleExpanded();
          break;
        // Backspace and GoBack are how some remotes send Back.
        case "Escape":
        case "Backspace":
        case "GoBack":
          // Open popovers close themselves on Escape; only collapse the
          // full-screen view when nothing else is consuming the key.
          if (expanded && !document.querySelector("[role='menu'], [role='dialog']")) {
            // Claimed, so the page-level Back key doesn't also leave the page.
            e.preventDefault();
            onCollapse();
          }
          break;
      }
    }

    // The arrows come last, on window after spatial navigation, and only while
    // nothing holds keyboard focus. Otherwise a loaded audiobook would keep a
    // remote from moving around the app.
    function handleArrow(e: KeyboardEvent) {
      if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey) return;
      if (isField(e.target as HTMLElement)) return;
      const active = document.activeElement;
      if (active && active !== document.body && !isClickedFocus()) return;
      switch (e.key) {
        case "ArrowLeft":
          skip(-skipBack);
          break;
        case "ArrowRight":
          skip(skipForward);
          break;
        case "ArrowUp":
          setVolume(Math.min(1, volume + 0.05));
          if (muted) setMuted(false);
          break;
        case "ArrowDown":
          setVolume(Math.max(0, volume - 0.05));
          break;
        default:
          return;
      }
      e.preventDefault();
    }

    document.addEventListener("keydown", handleKeyDown);
    window.addEventListener("keydown", handleArrow);
    return () => {
      document.removeEventListener("keydown", handleKeyDown);
      window.removeEventListener("keydown", handleArrow);
    };
  }, [
    expanded,
    hasFile,
    muted,
    nextChapter,
    onCollapse,
    onToggleExpanded,
    prevChapter,
    rate,
    setMuted,
    setRate,
    setVolume,
    skip,
    skipBack,
    skipForward,
    togglePlay,
    videoSessionActive,
    volume,
  ]);
}
