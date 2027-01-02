import { act, render, screen, waitFor } from "@testing-library/react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { SettingRow } from "@/components/settings/SettingRow";
import { Skeleton } from "@/components/ui/skeleton";
import { AppIntlProvider, createAppIntl } from "@/i18n";
import { revealSetting as startReveal } from "./settingReveal";

const row = (label: string) => (
  <SettingRow key={label} label={label} control={(id) => <input id={id} />} />
);
const marked = () => document.querySelector("[data-setting-revealed]");

const scrolledTo = vi.fn<(element: Element) => void>();
const { scrollIntoView } = Element.prototype;

// Like the page does when it goes away, every test stops the reveals it started:
// one left running scrolls on its next frame, which can land in a later test.
const reveals: (() => void)[] = [];
const revealSetting: typeof startReveal = (...args) => {
  const stop = startReveal(...args);
  reveals.push(stop);
  return stop;
};

beforeEach(() => {
  Element.prototype.scrollIntoView = function (this: Element) {
    scrolledTo(this);
  };
});
afterEach(() => {
  // Before the real timers are back: a fake frame can only be cancelled on the fake clock.
  act(() => reveals.splice(0).forEach((stop) => stop()));
  Element.prototype.scrollIntoView = scrollIntoView;
  scrolledTo.mockReset();
  localStorage.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("revealSetting", () => {
  it("replaces the fallback when capabilities arrive late", async () => {
    vi.useFakeTimers();
    const { container, rerender } = render(row("Marker source"));
    const stop = revealSetting(container, ["Detect intros", "Marker source"]);
    await vi.advanceTimersByTimeAsync(2100);
    expect(document.activeElement).toContainElement(screen.getByLabelText("Marker source"));

    rerender(<>{["Marker source", "Detect intros"].map(row)}</>);
    await vi.advanceTimersByTimeAsync(50);
    expect(marked()).toContainElement(screen.getByLabelText("Detect intros"));
    expect(document.activeElement).toBe(marked());
    stop();
  });

  it("follows a replaced control but stops when the person takes over", async () => {
    vi.useFakeTimers();
    const page = (revision: number) => <section key={revision}>{row("Placement")}</section>;
    const { container, rerender } = render(page(1));
    revealSetting(container, ["Placement"]);
    await vi.advanceTimersByTimeAsync(50);
    rerender(page(2));
    await vi.advanceTimersByTimeAsync(50);
    expect(marked()).toContainElement(screen.getByLabelText("Placement"));
    expect(document.activeElement).toBe(marked());

    window.dispatchEvent(new Event("pointerdown"));
    rerender(page(3));
    await vi.advanceTimersByTimeAsync(50);
    expect(marked()).toBeNull();
  });

  it("does not mark a profile status badge as a PIN editor", async () => {
    vi.useFakeTimers();
    const { container } = render(
      <>
        {row("Profiles")}
        <div>
          <span data-slot="badge">PIN</span>
        </div>
      </>,
    );
    revealSetting(container, ["PIN", "Profiles"]);
    await vi.runAllTimersAsync();
    expect(scrolledTo).toHaveBeenCalledWith(
      screen.getByLabelText("Profiles").closest("[data-setting-row]"),
    );
  });

  it("clears the previous mark and gives a repeated pick its full time", async () => {
    vi.useFakeTimers();
    const { container } = render(<>{["Name", "Subtitle"].map(row)}</>);
    const stop = revealSetting(container, ["Name"]);
    await vi.advanceTimersByTimeAsync(1000);
    stop();
    const again = revealSetting(container, ["Subtitle"]);
    expect(document.querySelectorAll("[data-setting-revealed]")).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1000);
    again();
    revealSetting(container, ["Subtitle"]);
    await vi.advanceTimersByTimeAsync(1600);
    expect(marked()).toContainElement(screen.getByLabelText("Subtitle"));
    await vi.runAllTimersAsync();
    expect(marked()).toBeNull();
  });

  it("opens only the closed section that holds the setting, for this visit", async () => {
    const { container } = render(
      <>
        <AdvancedSection id="one" title="First">
          {row("Worker count")}
        </AdvancedSection>
        <AdvancedSection id="two" title="Second">
          {row("Buffer ahead")}
        </AdvancedSection>
      </>,
    );

    // Scrolling before the first section closes again would overshoot.
    scrolledTo.mockImplementation(() => expect(screen.queryByLabelText("Worker count")).toBeNull());
    revealSetting(container, ["Buffer ahead"]);

    const input = await screen.findByLabelText("Buffer ahead");
    await waitFor(() => expect(scrolledTo).toHaveBeenCalledOnce());
    expect(scrolledTo).toHaveReturned();
    expect(input).toBeVisible();
    expect(document.activeElement).toContainElement(input);
    expect(localStorage).toHaveLength(0);
  });

  it("keeps the section open when the page loads after the search for the row began", async () => {
    // Rendered as the app does it: `render` would run effects before the row is looked for.
    vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", false);
    const container = document.body.appendChild(document.createElement("div"));
    const stop = revealSetting(container, ["Buffer ahead"]);
    const root = createRoot(container);
    root.render(
      <AppIntlProvider intl={createAppIntl("en", {})}>
        <AdvancedSection id="one" title="First">
          {row("Buffer ahead")}
        </AdvancedSection>
      </AppIntlProvider>,
    );

    await vi.waitFor(() => expect(scrolledTo).toHaveBeenCalled());
    await new Promise((resolve) => setTimeout(resolve));
    expect(marked()).not.toBeNull();
    stop();
    root.unmount();
    container.remove();
  });

  it("closes the sections again when the person moves on before the setting shows", async () => {
    const { container } = render(
      <AdvancedSection id="one" title="First">
        {row("Worker count")}
      </AdvancedSection>,
    );

    revealSetting(container, ["Not on this page"]);
    await screen.findByLabelText("Worker count");
    window.dispatchEvent(new Event("pointerdown"));

    await waitFor(() => expect(screen.queryByLabelText("Worker count")).toBeNull());
  });

  it("opens a closed section for the second setting of a name, though the first is in view", async () => {
    const { container } = render(
      <>
        {row("Tone mapping")}
        <AdvancedSection id="one" title="Previews">
          {["Size", "Tone mapping"].map(row)}
        </AdvancedSection>
      </>,
    );

    revealSetting(container, ["Tone mapping", "Size", "Tone mapping"]);

    await waitFor(() => expect(marked()).not.toBeNull());
    expect(marked()).toContainElement(screen.getAllByLabelText("Tone mapping")[1]!);
  });

  it("finds a setting that has the name of the section above it", () => {
    const { container } = render(
      <>
        <h3>Provider</h3>
        {row("Provider")}
      </>,
    );

    revealSetting(container, ["Provider", "Provider"]);

    expect(marked()).toContainElement(screen.getByLabelText("Provider"));
  });

  it("goes to the closest setting above one that is hidden, without marking it", () => {
    vi.useFakeTimers();
    const { container } = render(<>{["Section", "Engine"].map(row)}</>);

    revealSetting(container, ["Engine address", "Engine", "Section"]);
    act(() => void vi.runAllTimers());

    expect(scrolledTo).toHaveBeenCalledOnce();
    expect(scrolledTo.mock.calls[0]![0]).toContainElement(screen.getByLabelText("Engine"));
    expect(document.activeElement).toContainElement(screen.getByLabelText("Engine"));
    expect(marked()).toBeNull();
  });

  it("waits for a slow page instead of settling for a heading above the setting", () => {
    vi.useFakeTimers();
    const page = (loading: boolean) => (
      <>
        <h3>General</h3>
        {loading ? <Skeleton /> : row("Request limit")}
      </>
    );
    const { container, rerender } = render(page(true));

    revealSetting(container, ["Request limit", "General"]);
    act(() => void vi.advanceTimersByTime(3000));
    expect(scrolledTo).not.toHaveBeenCalled();

    rerender(page(false));
    vi.useRealTimers();
    return waitFor(() => expect(marked()).toContainElement(screen.getByLabelText("Request limit")));
  });

  it("cancels pending focus even when the lookup deadline just elapsed", async () => {
    vi.useFakeTimers();
    const { container } = render(
      <>
        {row("Section")}
        <Skeleton />
      </>,
    );
    revealSetting(container, ["Missing", "Section"]);
    await vi.advanceTimersByTimeAsync(8000);
    window.dispatchEvent(new Event("pointerdown"));
    await vi.advanceTimersByTimeAsync(50);
    expect(scrolledTo).not.toHaveBeenCalled();
  });

  it("retains a fallback inside Advanced when the deadline expires", async () => {
    vi.useFakeTimers();
    const { container } = render(
      <>
        <AdvancedSection id="workers">{row("Placement")}</AdvancedSection>
        <Skeleton />
      </>,
    );
    act(() => {
      revealSetting(container, ["Missing", "Placement"]);
    });
    await act(() => vi.advanceTimersByTimeAsync(8100));
    expect(screen.getByLabelText("Placement")).toBeVisible();
    expect(document.activeElement).toBe(
      screen.getByLabelText("Placement").closest("[data-setting-row]"),
    );
  });

  it("goes to the heading when a page never finishes loading", () => {
    vi.useFakeTimers();
    const { container } = render(
      <>
        {row("Section")}
        <Skeleton />
      </>,
    );

    revealSetting(container, ["Request limit", "Section"]);
    act(() => void vi.runAllTimers());

    expect(scrolledTo.mock.calls[0]![0]).toContainElement(screen.getByLabelText("Section"));
  });

  it("scrolls back when content above loads late, until the person takes over", () => {
    let resized = () => {};
    vi.stubGlobal(
      "ResizeObserver",
      class {
        constructor(callback: () => void) {
          resized = callback;
        }
        observe() {}
        disconnect() {
          resized = () => {};
        }
      },
    );
    vi.useFakeTimers();
    const { container } = render(row("Hide watched items"));
    revealSetting(container, ["Hide watched items"]);
    act(() => void vi.advanceTimersByTime(100));
    scrolledTo.mockClear();

    const target = marked()!;
    target.getBoundingClientRect = () => ({ top: 2353, bottom: 2400 }) as DOMRect;
    resized();
    expect(scrolledTo).toHaveBeenCalledOnce();

    window.dispatchEvent(new Event("wheel"));
    resized();
    expect(scrolledTo).toHaveBeenCalledOnce();
  });
});
