import { Component, StrictMode, Suspense, type ReactNode } from "react";
import { act, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { ENGLISH_APP_LOCALE, setAppLocale } from "@/lib/appLocale";
import {
  extraMessagesRequestVersion,
  loadExtraTranslations,
  registerLocaleProvider,
  settleExtraLoad,
  subscribeExtraRequest,
} from "./catalog";
import { createAppIntl, setAppIntl } from "./format";
import { lazyWithExtraMessages } from "./lazy";

class Boundary extends Component<{ children: ReactNode }, { failed: boolean }> {
  override state = { failed: false };
  static getDerivedStateFromError() {
    return { failed: true };
  }
  override render() {
    return this.state.failed ? <p>failed</p> : this.props.children;
  }
}

it("loads the text again when a route reopens soon after its first text load failed", async () => {
  vi.useFakeTimers({ toFake: ["Date"] });
  const consoleError = vi.spyOn(console, "error").mockImplementation(() => undefined);
  setAppLocale({ ...ENGLISH_APP_LOCALE, language: "de", catalog: "de", formatLocale: "de-DE" });
  setAppIntl(createAppIntl("de", {}));
  // A LocaleProvider stand-in whose first extra load fails.
  const versions: number[] = [];
  const unregister = registerLocaleProvider();
  const unsubscribe = subscribeExtraRequest(() => {
    const version = extraMessagesRequestVersion();
    if (versions.includes(version)) return;
    versions.push(version);
    const fail = versions.length === 1;
    void loadExtraTranslations("de").then(({ messages }) => {
      setAppIntl(createAppIntl("de", messages), { extra: !fail });
      settleExtraLoad(fail ? new Error("chunk 503") : undefined);
    });
  });
  const Page = lazyWithExtraMessages(async () => ({ default: () => <p>loaded</p> }));
  // Awaited: React parks a `use()` suspension inside a synchronous act().
  const open = async () => {
    let view: ReturnType<typeof render> | undefined;
    await act(async () => {
      view = render(
        <StrictMode>
          <Boundary>
            <Suspense fallback={null}>
              <Page />
            </Suspense>
          </Boundary>
        </StrictMode>,
      );
    });
    return view!;
  };

  try {
    const first = await open();
    await screen.findByText("failed");
    first.unmount();

    vi.advanceTimersByTime(500);
    await open();
    await screen.findByText("loaded");
    expect(versions).toHaveLength(2);
  } finally {
    unsubscribe();
    unregister();
    setAppIntl(createAppIntl("en", {}));
    setAppLocale(ENGLISH_APP_LOCALE);
    consoleError.mockRestore();
    vi.useRealTimers();
  }
});
