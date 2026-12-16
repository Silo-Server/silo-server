import { detachedMediaPlaying, onDetachedMediaChange } from "@/lib/detachedMedia";

/**
 * Coordinates playback activity across tabs so automatic speed tests and
 * manual speed tests never compete with active or loading media.
 */

/** How long after a playback start an automatic test holds off, at most. */
const PLAYBACK_START_QUIET_MS = 60_000;
/**
 * Shared Web Lock a tab holds while its media plays or a playback start is
 * loading, so a test in another tab can tell the link is busy. Shared mode
 * lets any number of tabs hold it at once.
 */
const MEDIA_LOCK_NAME = "silo-media-active";
/** Tells other tabs that playback started or ended here, so their tests yield or resume. */
const PLAYBACK_CHANNEL_NAME = "silo-playback-start";

interface MediaActivityHooks {
  /** Called when cancelBandwidthProbe stops an active probe and bumps its cancel epoch. */
  onPlaybackStarted: () => void;
  /** Called when live media or another tab starts playing and stops an active probe. */
  onPlayingDetected: () => void;
  /** Called when a media element is released and no media remains active in this tab. */
  onMediaIdleReleased: () => void;
}

let hooks: MediaActivityHooks | undefined;

export function configureMediaActivityHooks(next: MediaActivityHooks): void {
  hooks = next;
}

/**
 * When playback last started in this tab, and when another tab said it did.
 * Automatic tests hold off for a while after a start, since a stream that has
 * just started is still loading; Test speed does not.
 */
let lastPlaybackStartAt: number | undefined;
let otherTabPlaybackStartAt: number | undefined;
/** Counts starts and source loads, so only the latest can end the hold. */
let startGeneration = 0;

let releasePlayingHold: (() => void) | undefined;
/** Releases the hold a playback start takes while its media loads. */
let releaseStartHold: (() => void) | undefined;
let mediaTrackingInstalled = false;
let playbackChannel: BroadcastChannel | undefined;

export function lockManager(): LockManager | undefined {
  return typeof navigator === "undefined" ? undefined : navigator.locks;
}

/** Holds the media lock until `until` settles. */
function holdMediaLock(until: Promise<void>): void {
  void lockManager()
    ?.request(MEDIA_LOCK_NAME, { mode: "shared" }, () => until)
    .catch(() => undefined);
}

/** Whether media in this page plays, or has been asked to play and is loading. */
function mediaPlaying(): boolean {
  if (detachedMediaPlaying()) return true;
  if (typeof document === "undefined") return false;
  return Array.from(document.querySelectorAll("video, audio")).some(
    (media) => !(media as HTMLMediaElement).paused && !(media as HTMLMediaElement).ended,
  );
}

/** Whether this tab's media plays or a playback start is still loading. */
export function mediaActiveHere(): boolean {
  return mediaPlaying() || releaseStartHold !== undefined;
}

/** Whether any recent playback start in this tab or another holds off automatic tests. */
export function inPlaybackStartQuietPeriod(now = Date.now()): boolean {
  const quiet = (at: number | undefined) => at !== undefined && now - at < PLAYBACK_START_QUIET_MS;
  return quiet(lastPlaybackStartAt) || quiet(otherTabPlaybackStartAt);
}

/**
 * Holds the media lock while any media in this tab is playing. Media that
 * starts playing also stops a running test, and takes over from the hold of
 * the playback start that loaded it.
 */
function syncPlayingHold(): void {
  if (mediaPlaying()) {
    hooks?.onPlayingDetected();
    if (!releasePlayingHold) {
      holdMediaLock(
        new Promise<void>((resolve) => {
          releasePlayingHold = resolve;
        }),
      );
    }
    releaseStartHold?.();
    return;
  }
  releasePlayingHold?.();
  releasePlayingHold = undefined;
}

/** Holds the media lock while a playback start loads, for at most the quiet period. */
function holdPlaybackStart(): void {
  releaseStartHold?.();
  let resolveHold: () => void = () => undefined;
  holdMediaLock(
    new Promise<void>((resolve) => {
      resolveHold = resolve;
    }),
  );
  const timer = setTimeout(() => release(), PLAYBACK_START_QUIET_MS);
  const release = () => {
    clearTimeout(timer);
    if (releaseStartHold === release) releaseStartHold = undefined;
    resolveHold();
  };
  releaseStartHold = release;
}

function onOtherTabPlayback(event: MessageEvent): void {
  if (event.data === "end") {
    otherTabPlaybackStartAt = undefined;
    return;
  }
  otherTabPlaybackStartAt = Date.now();
  hooks?.onPlayingDetected();
}

export function installMediaTracking(): void {
  if (!playbackChannel && typeof BroadcastChannel !== "undefined") {
    try {
      playbackChannel = new BroadcastChannel(PLAYBACK_CHANNEL_NAME);
      playbackChannel.onmessage = onOtherTabPlayback;
    } catch {
      // Cross-tab notice is optional; without it each tab guards itself.
    }
  }
  if (mediaTrackingInstalled || typeof document === "undefined") return;
  mediaTrackingInstalled = true;
  // Media events do not bubble; capturing on the document sees them all.
  for (const type of ["play", "playing", "pause", "ended", "emptied"]) {
    document.addEventListener(type, syncPlayingHold, true);
  }
  onDetachedMediaChange(syncPlayingHold);
}

/** Whether some tab, this one included, is playing or starting media. */
export async function mediaActiveInAnyTab(locks: LockManager): Promise<boolean> {
  // Media removed without a release may have left this tab's own hold behind.
  syncPlayingHold();
  if (typeof locks.query !== "function") return false;
  const state = await locks.query();
  return state.held?.some((lock) => lock.name === MEDIA_LOCK_NAME) ?? false;
}

/**
 * A playback start ended without media to load: it failed, the viewer left
 * before it loaded, or its player went away. The quiet period and the
 * start's hold end with it.
 */
export function playbackStartEnded(): void {
  if (lastPlaybackStartAt === undefined && !releaseStartHold) return;
  lastPlaybackStartAt = undefined;
  releaseStartHold?.();
  try {
    playbackChannel?.postMessage("end");
  } catch {
    // Cross-tab notice is optional.
  }
}

/**
 * A player reset or removed its media element. A removed element's media
 * events no longer reach the document, so the hold is synced here, and a
 * removed one also ends the playback start it was loading.
 */
export function mediaElementReleased(element: HTMLMediaElement): void {
  if (!element.isConnected) playbackStartEnded();
  syncPlayingHold();
  if (!mediaActiveHere()) {
    hooks?.onMediaIdleReleased();
  }
}

/**
 * Called when playback starts and when a player loads a new source: stops a
 * running test so it does not compete with playback, and holds tests off
 * while the media loads. The next look tries again. The returned function
 * ends the hold for a start that loads nothing, unless a later start or
 * source load has taken it over.
 */
export function cancelBandwidthProbe(): () => void {
  hooks?.onPlaybackStarted();
  const generation = ++startGeneration;
  lastPlaybackStartAt = Date.now();
  // Tell other tabs: a test running there stops now, and the lock keeps new
  // ones off until the playing hold takes over, the player goes away or the
  // start settles. This is best effort: a browser that refuses cross-tab APIs
  // (some privacy modes throw SecurityError) must never keep playback from
  // starting.
  try {
    installMediaTracking();
    playbackChannel?.postMessage("start");
    holdPlaybackStart();
  } catch {
    // Local cancellation above already happened.
  }
  return () => {
    if (generation === startGeneration) playbackStartEnded();
  };
}

/**
 * Called when a player loads a new source: holds tests off as
 * cancelBandwidthProbe does, and returns the function to call once the
 * source has loaded and stays paused. That ends the hold, so Test speed may
 * run here and in other tabs, but neither the quiet period that holds
 * automatic tests nor the hold of a later start or source load.
 */
export function sourceLoadStarted(): () => void {
  cancelBandwidthProbe();
  const generation = startGeneration;
  return () => {
    if (generation === startGeneration) releaseStartHold?.();
  };
}

/** Clears start-quiet timers and channel on probe schedule stop. */
export function resetMediaActivityOnStop(): void {
  lastPlaybackStartAt = undefined;
  otherTabPlaybackStartAt = undefined;
  releaseStartHold?.();
  playbackChannel?.close();
  playbackChannel = undefined;
}

/** Releases playing hold for test cleanup. */
export function resetPlayingHoldForTests(): void {
  releasePlayingHold?.();
  releasePlayingHold = undefined;
}
