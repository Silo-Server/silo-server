import { lazy } from "react";

/** Downloads the sheet's code; replaceable so a test can fail a download. */
export const introSheetChunk = { load: () => import("./IntroSheet") };

const create = () =>
  lazy(() => introSheetChunk.load().then((module) => ({ default: module.IntroSheet })));

/** The sheet, loaded on first render. */
export let LazyIntroSheet = create();

/** React keeps a failed import; a retry needs a new lazy component. */
export function reloadIntroSheet(): void {
  LazyIntroSheet = create();
}
