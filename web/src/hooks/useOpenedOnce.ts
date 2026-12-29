import { useState } from "react";

/**
 * Whether `open` has been true since mount. A lazy dialog renders from then on
 * and stays mounted once closed, so it animates out and runs its own close
 * handling (such as aborting a search in flight), as an eager one does.
 */
export function useOpenedOnce(open: boolean): boolean {
  const [opened, setOpened] = useState(open);
  if (open && !opened) setOpened(true);
  return opened || open;
}
