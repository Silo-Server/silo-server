import { createContext, useContext } from "react";

export interface StepDialogScroll {
  /** True when the dialog header scrolls with the body in one scroll container. */
  scrollHeader: boolean;
  /** The dialog's outer scroll container while `scrollHeader` is true, else null. */
  scroller: HTMLDivElement | null;
  /** Reserve top scroll padding for a sticky bar inside the dialog's scroll container. */
  setScrollPaddingTop: (px: number | null) => void;
}

export const StepDialogScrollContext = createContext<StepDialogScroll>({
  scrollHeader: false,
  scroller: null,
  setScrollPaddingTop: () => {},
});

export function useStepDialogScroll(): StepDialogScroll {
  return useContext(StepDialogScrollContext);
}
