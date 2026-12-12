import { createContext } from "react";

/** The season row's scrolling viewport, which clips the cards in it. */
export const SeasonRowViewport = createContext<HTMLElement | null>(null);
