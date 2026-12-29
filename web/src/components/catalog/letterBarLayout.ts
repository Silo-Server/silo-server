import { useMediaQuery } from "@/hooks/useMediaQuery";
import { useTextScaleFactor } from "@/hooks/useTheme";

export type LetterBarColumns = 1 | 2;

/**
 * The window height one column of 27 letters needs, in the app's rem. The
 * rail is the window less 14rem, so this leaves each row about 0.84rem: room
 * for the 0.6875rem letter. At the default text size it is 600px.
 */
const ONE_COLUMN_MIN_HEIGHT_REM = 37.5;

/**
 * Whether the A–Z rail fits in one column or wraps into two. A short window
 * or large text wraps it. A media query's rem is the browser's default size,
 * which already follows a larger browser font; Silo's Text size is applied on
 * top, so the breakpoint grows by its factor.
 */
export function useLetterBarColumns(): LetterBarColumns {
  const minHeight = ONE_COLUMN_MIN_HEIGHT_REM * useTextScaleFactor();
  return useMediaQuery(`(height < ${minHeight}rem)`) ? 2 : 1;
}
