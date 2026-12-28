interface NativeAudioTracks extends EventTarget {
  readonly length: number;
  readonly [index: number]: { enabled: boolean };
}

/**
 * Starts an original file on the audio track its plan names. WebKit otherwise
 * picks the track in the user's language, whatever the file's default is, and
 * lists an MP4's tracks only some time after `loadedmetadata`. It can also
 * switch back while it loads, so the selection holds until playback starts.
 * From then on a choice in the browser's own controls stands. Browsers without
 * `audioTracks` are left alone. Returns a function that stops the selection.
 */
export function selectNativeAudioTrack(
  media: HTMLMediaElement,
  ordinal: number | null | undefined,
): () => void {
  const tracks = (media as HTMLMediaElement & { audioTracks?: NativeAudioTracks }).audioTracks;
  if (ordinal == null || typeof tracks?.addEventListener !== "function") return () => {};
  const select = () => {
    // A list still filling up may not hold the planned track yet.
    if (ordinal >= tracks.length) return;
    for (let index = 0; index < tracks.length; index++) {
      const track = tracks[index];
      if (track && track.enabled !== (index === ordinal)) track.enabled = index === ordinal;
    }
  };
  const stop = () => {
    tracks.removeEventListener("addtrack", select);
    tracks.removeEventListener("change", select);
    media.removeEventListener("playing", stop);
  };
  tracks.addEventListener("addtrack", select);
  tracks.addEventListener("change", select);
  media.addEventListener("playing", stop);
  select();
  return stop;
}
