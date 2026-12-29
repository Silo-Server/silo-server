import { createContext } from "react";

/** A small dock can put text cues beside the picture instead of over it. */
export const PlayerCaptionContext = createContext<HTMLElement | null>(null);
