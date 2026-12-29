import { cleanup } from "@testing-library/react";
import { afterEach, beforeEach, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";

const BROWSER_METHODS = [
  "hasPointerCapture",
  "setPointerCapture",
  "releasePointerCapture",
  "scrollIntoView",
] as const;

/**
 * Registers the session every autoscan admin test runs under: clean storage, a
 * synthetic admin with a PIN-proven profile, and global stubs undone after each
 * test. `pointerCapture` also stubs the element methods Radix needs in jsdom and
 * restores the originals afterwards.
 */
export function setupAutoscanAdmin({
  profileId = "a",
  profileToken = "pin-a",
  pointerCapture = false,
} = {}) {
  const originals = BROWSER_METHODS.map((name) =>
    Object.getOwnPropertyDescriptor(HTMLElement.prototype, name),
  );
  beforeEach(() => {
    if (pointerCapture) {
      vi.stubGlobal("PointerEvent", MouseEvent);
      for (const name of BROWSER_METHODS)
        Object.defineProperty(HTMLElement.prototype, name, {
          configurable: true,
          value: name === "hasPointerCapture" ? () => false : () => {},
        });
    }
    localStorage.clear();
    sessionStorage.clear();
    setAccessToken("synthetic-admin");
    setRefreshToken(null);
    setProfileId(profileId);
    setProfileToken(profileToken);
  });
  afterEach(() => {
    cleanup();
    if (pointerCapture)
      BROWSER_METHODS.forEach((name, index) => {
        const original = originals[index];
        if (original) Object.defineProperty(HTMLElement.prototype, name, original);
        else Reflect.deleteProperty(HTMLElement.prototype, name);
      });
    vi.unstubAllGlobals();
  });
}
