import {
  createContext,
  useContext,
  useEffect,
  useMemo,
  useState,
  type Dispatch,
  type RefObject,
} from "react";

import {
  captionScreen,
  NO_CAPTIONS,
  type CaptionCue,
  type CaptionScreen,
} from "@/lib/tv/liveCaptions";

const sameScreen = (a: CaptionScreen, b: CaptionScreen) =>
  a.anchor === b.anchor &&
  a.rows.length === b.rows.length &&
  a.rows.every(
    (row, index) => row.key === b.rows[index]!.key && row.indent === b.rows[index]!.indent,
  );
/** A caption track the viewer asked for, as the next stream can have it too: by its name and its place. */
interface CaptionWish {
  label: string;
  number: number;
}
/**
 * The viewer's caption choice, null for off. A player goes with every channel
 * change and every recovery of its stream, so the page around it holds the
 * choice. A player with no page around it holds its own.
 */
export const CaptionWishContext = createContext<
  readonly [CaptionWish | null, Dispatch<CaptionWish | null>] | null
>(null);
export const useCaptionWish = () => useState<CaptionWish | null>(null);

interface CaptionChoice {
  track: TextTrack;
  number: number;
}
/** The track wished for, else one of the same name, else the first. */
const choiceFor = (choices: CaptionChoice[], { label, number }: CaptionWish) => {
  const named = choices.filter(({ track }) => track.label === label);
  return named.find((choice) => choice.number === number) ?? named[0] ?? choices[0];
};

const isCaptions = (track: TextTrack) => track.kind === "captions" || track.kind === "subtitles";

/**
 * A live channel's closed captions: whether the stream has any, whether the
 * viewer has them on, and the rows to draw now.
 *
 * Where the player's HLS library decodes the captions, their track is kept
 * hidden: the browser draws nothing, the cues still come and go, and the
 * page draws the ones on screen in the profile's subtitle appearance
 * (`LiveCaptions`). Where the browser plays the stream itself (an iPhone)
 * the captions are its own to draw, and the track is shown.
 */
export function useLiveCaptions(
  videoRef: RefObject<HTMLVideoElement | null>,
  /** The browser plays the stream itself: its captions cannot be drawn here. */
  nativeHls: RefObject<boolean>,
  /** The stream says it carries captions. */
  offered: boolean,
) {
  const [choices, setChoices] = useState<CaptionChoice[]>([]);
  const own = useCaptionWish();
  const [wish, setWish] = useContext(CaptionWishContext) ?? own;
  const selected = useMemo(
    () => (offered && wish && choiceFor(choices, wish)?.track) || null,
    [choices, offered, wish],
  );
  const [screen, setScreen] = useState<CaptionScreen>(NO_CAPTIONS);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const tracks = video.textTracks;
    // Browser order can change when a track arrives late. Keep the choice
    // and its fallback number attached to the actual TextTrack.
    const numbers = new WeakMap<TextTrack, number>();
    let nextNumber = 1;
    const update = () => {
      const captions = Array.from(tracks).filter(isCaptions);
      setChoices(
        captions.map((track) => {
          if (!numbers.has(track)) numbers.set(track, nextNumber++);
          return { track, number: numbers.get(track)! };
        }),
      );
    };
    tracks.addEventListener?.("addtrack", update);
    tracks.addEventListener?.("removetrack", update);
    update();
    return () => {
      tracks.removeEventListener?.("addtrack", update);
      tracks.removeEventListener?.("removetrack", update);
    };
  }, [videoRef]);

  useEffect(() => {
    const native = nativeHls.current;
    for (const { track } of choices) {
      track.mode = native && track === selected ? "showing" : "hidden";
    }
    const read = () => {
      const cues = !native && selected?.activeCues;
      const next = captionScreen(cues ? (Array.from(cues) as unknown as CaptionCue[]) : null);
      setScreen((shown) => (sameScreen(shown, next) ? shown : next));
    };
    selected?.addEventListener?.("cuechange", read);
    read();
    return () => {
      selected?.removeEventListener?.("cuechange", read);
      if (native && selected) selected.mode = "hidden";
    };
  }, [choices, nativeHls, selected]);

  const available = offered && choices.length > 0;
  const choose = (choice: CaptionChoice | undefined) =>
    setWish(choice ? { label: choice.track.label, number: choice.number } : null);
  return {
    available,
    choices,
    selected,
    select: (track: TextTrack | null) => choose(choices.find((choice) => choice.track === track)),
    on: selected !== null,
    toggle: () => {
      if (available) choose(selected ? undefined : choices[0]);
    },
    screen,
  };
}
