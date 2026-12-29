import { createContext, useContext, useEffect } from "react";

export type SetupStep = "account" | "media" | "playback" | "choices" | "backups" | "ai";

/** What a screen shows on the stage behind it. */
export interface SetupScene {
  /** "ready" is the last screen, past the steps. */
  step: SetupStep | "ready";
  /** The person's own words, set into the step's bar of the logo. */
  words?: string[];
  /** How far along the step is, 0 to 1. The light rises with it. */
  progress?: number;
}

export type ShowScene = (scene: SetupScene) => void;

export const StageContext = createContext<ShowScene>(() => {});

/** Puts a scene on the stage and leaves it there until another screen has one. */
export function useSetupScene({ step, words = [], progress = 0 }: SetupScene) {
  const show = useContext(StageContext);
  // A list is new on every render; its text says whether it changed.
  const text = JSON.stringify(words);
  useEffect(() => {
    show({ step, words: JSON.parse(text) as string[], progress });
  }, [show, step, text, progress]);
}
