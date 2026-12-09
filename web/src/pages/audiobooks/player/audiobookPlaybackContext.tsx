import {
  createContext,
  lazy,
  Suspense,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { toast } from "sonner";
import {
  getAccessToken,
  getAuthContextVersion,
  getDeviceHeaders,
  getProfileToken,
  refreshAuthentication,
} from "@/api/client";
import { LocalErrorBoundary } from "@/components/LocalErrorBoundary";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { ensureExtraMessages, useT } from "@/i18n";
import type { AudiobookFile } from "@/lib/audiobooks/types";
import { PlayerConfigProvider, type PlayerConfig } from "@/player/context/PlayerConfigContext";
import { storage } from "@/utils/storage";
import type { AudiobookPlayerControls, AudiobookPlayerStatus } from "./AudiobookPlayer";

const AudiobookPlayer = lazy(() =>
  Promise.all([import("./AudiobookPlayer"), ensureExtraMessages()]).then(([module]) => module),
);

/** The root property MiniBar publishes its height on, and the provider clears. */
export const AUDIOBOOK_BAR_HEIGHT_PROPERTY = "--audiobook-bar-height";

export interface AudiobookPlaybackStartInput {
  contentId: string;
  title: string;
  author?: string;
  narrator?: string;
  posterUrl?: string;
  /** The cover's thumbhash; the Now Listening view takes its tint from it. */
  posterThumbhash?: string;
  files: AudiobookFile[];
  initialPositionSeconds?: number;
  autoPlay?: boolean;
}

interface ActiveAudiobookPlayback extends AudiobookPlaybackStartInput {
  requestKey: number;
}

export interface AudiobookPlaybackControllerValue {
  active: AudiobookPlayerStatus | null;
  activeRequest: ActiveAudiobookPlayback | null;
  isBackgroundBarVisible: boolean;
  startPlayback: (input: AudiobookPlaybackStartInput) => void;
  stopPlayback: () => void;
  toggleActivePlayback: () => void;
}

const AudiobookPlaybackControllerContext = createContext<AudiobookPlaybackControllerValue | null>(
  null,
);

export function useAudiobookPlaybackController() {
  return useContext(AudiobookPlaybackControllerContext);
}

export function AudiobookPlaybackProvider({ children }: { children: ReactNode }) {
  const [activeRequest, setActiveRequest] = useState<ActiveAudiobookPlayback | null>(null);
  const [active, setActive] = useState<AudiobookPlayerStatus | null>(null);
  const [controls, setControls] = useState<AudiobookPlayerControls | null>(null);
  const { profile } = useCurrentProfile();
  const t = useT();
  const profileId = profile?.id ?? null;
  const playbackProfileRef = useRef<string | null>(null);
  const playerConfig = useMemo<PlayerConfig>(
    () => ({
      apiBaseUrl: "/api/v2",
      getAccessToken: () => getAccessToken(),
      getProfileId: () => storage.get(storage.KEYS.PROFILE_ID),
      getProfileToken: () => getProfileToken(),
      getDeviceHeaders,
      refreshToken: refreshAuthentication,
      getAuthContext: getAuthContextVersion,
    }),
    [],
  );

  const startPlayback = useCallback((input: AudiobookPlaybackStartInput) => {
    setControls(null);
    setActive(null);
    setActiveRequest((previous) => ({
      ...input,
      requestKey:
        previous?.contentId === input.contentId
          ? previous.requestKey
          : (previous?.requestKey ?? 0) + 1,
    }));
  }, []);

  const stopPlayback = useCallback(() => {
    setControls(null);
    setActive(null);
    setActiveRequest(null);
  }, []);

  // React.lazy keeps a failed chunk import failed, so the player can't start
  // again until the page reloads; say so instead of dropping the tap.
  const handlePlayerFailed = useCallback(() => {
    stopPlayback();
    toast.error(t("web.shell.errorBoundary.title"), {
      description: t("web.shell.errorBoundary.description"),
      action: {
        label: t("web.shell.errorBoundary.refresh"),
        onClick: () => window.location.reload(),
      },
    });
  }, [stopPlayback, t]);

  // The book belongs to the profile that started it: a profile switch must
  // not keep it playing or report its progress under the new profile.
  useEffect(() => {
    if (!activeRequest) {
      playbackProfileRef.current = null;
      return;
    }
    if (playbackProfileRef.current === null) {
      playbackProfileRef.current = profileId;
      return;
    }
    if (playbackProfileRef.current !== profileId) {
      playbackProfileRef.current = null;
      stopPlayback();
    }
  }, [activeRequest, profileId, stopPlayback]);

  // MiniBar leaves its height on the root while Now Listening covers it; drop
  // it once nothing is playing. Switching books keeps it until the next bar
  // measures its own.
  useLayoutEffect(() => {
    if (activeRequest) return;
    document.documentElement.style.removeProperty(AUDIOBOOK_BAR_HEIGHT_PROPERTY);
  }, [activeRequest]);

  const toggleActivePlayback = useCallback(() => {
    controls?.togglePlay();
  }, [controls]);

  const value = useMemo<AudiobookPlaybackControllerValue>(
    () => ({
      active,
      activeRequest,
      isBackgroundBarVisible: Boolean(activeRequest),
      startPlayback,
      stopPlayback,
      toggleActivePlayback,
    }),
    [active, activeRequest, startPlayback, stopPlayback, toggleActivePlayback],
  );

  return (
    <AudiobookPlaybackControllerContext.Provider value={value}>
      {children}
      {activeRequest && (
        <PlayerConfigProvider config={playerConfig}>
          {/* The player renders over every page: if its chunk fails to load,
            end this playback and say so instead of taking the page down. */}
          <LocalErrorBoundary onError={handlePlayerFailed}>
            <Suspense fallback={null}>
              <AudiobookPlayer
                key={`${activeRequest.contentId}-${activeRequest.requestKey}`}
                contentId={activeRequest.contentId}
                title={activeRequest.title}
                author={activeRequest.author}
                narrator={activeRequest.narrator}
                posterUrl={activeRequest.posterUrl}
                posterThumbhash={activeRequest.posterThumbhash}
                files={activeRequest.files}
                initialPositionSeconds={activeRequest.initialPositionSeconds}
                autoPlay={activeRequest.autoPlay}
                onClose={stopPlayback}
                onPlaybackStateChange={setActive}
                onControlsChange={setControls}
              />
            </Suspense>
          </LocalErrorBoundary>
        </PlayerConfigProvider>
      )}
    </AudiobookPlaybackControllerContext.Provider>
  );
}
