/** A text track as a browser gives one, for tests: its cues are set by the test, and a change is said aloud. */
export interface FakeTrack {
  kind: string;
  label: string;
  mode: string;
  activeCues: { text: string; line: number | "auto"; position: number | "auto" }[];
  addEventListener: (type: string, listener: () => void) => void;
  removeEventListener: (type: string, listener: () => void) => void;
  /** The cues on screen changed. */
  show: (...cues: [text: string, line: number, position?: number][]) => void;
  listeners: number;
}

export function fakeTrack(kind = "captions", label = ""): FakeTrack {
  const listeners = new Set<() => void>();
  const track: FakeTrack = {
    kind,
    label,
    // As the player's HLS library leaves a caption track it made.
    mode: "hidden",
    activeCues: [],
    addEventListener: (_type, listener) => void listeners.add(listener),
    removeEventListener: (_type, listener) => void listeners.delete(listener),
    show: (...cues) => {
      track.activeCues = cues.map(([text, line, position = 10]) => ({ text, line, position }));
      listeners.forEach((listener) => listener());
    },
    get listeners() {
      return listeners.size;
    },
  };
  return track;
}

/** A video's list of text tracks: tracks added later announce themselves. */
export function fakeTracks(...initial: FakeTrack[]) {
  const events = new EventTarget();
  const list = Object.assign([...initial], {
    addEventListener: events.addEventListener.bind(events),
    removeEventListener: events.removeEventListener.bind(events),
    add: (track: FakeTrack) => {
      list.push(track);
      events.dispatchEvent(new Event("addtrack"));
    },
    remove: (track: FakeTrack) => {
      list.splice(list.indexOf(track), 1);
      events.dispatchEvent(new Event("removetrack"));
    },
  });
  return list;
}
