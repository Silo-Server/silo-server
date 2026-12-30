import { render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { SettingRow } from "@/components/settings/SettingRow";
import { revealSetting } from "./settingReveal";

afterEach(() => localStorage.clear());

describe("revealSetting", () => {
  it("opens only the closed section that holds the setting, for this visit", async () => {
    const { container } = render(
      <>
        <AdvancedSection id="one" title="First">
          <SettingRow label="Worker count" control={(id) => <input id={id} />} />
        </AdvancedSection>
        <AdvancedSection id="two" title="Second">
          <SettingRow label="Buffer ahead" control={(id) => <input id={id} />} />
        </AdvancedSection>
      </>,
    );

    revealSetting(container, ["Buffer ahead"]);

    const input = await screen.findByLabelText("Buffer ahead");
    await waitFor(() => expect(screen.queryByLabelText("Worker count")).toBeNull());
    expect(input).toBeVisible();
    expect(document.activeElement).toContainElement(input);
    expect(localStorage).toHaveLength(0);
  });

  it("closes the sections again when the person moves on before the setting shows", async () => {
    const { container } = render(
      <AdvancedSection id="one" title="First">
        <SettingRow label="Worker count" control={(id) => <input id={id} />} />
      </AdvancedSection>,
    );

    revealSetting(container, ["Not on this page"]);
    await screen.findByLabelText("Worker count");
    window.dispatchEvent(new Event("pointerdown"));

    await waitFor(() => expect(screen.queryByLabelText("Worker count")).toBeNull());
  });

  it("scrolls to the closest setting above one that is hidden, without marking it", async () => {
    const scrolled: Element[] = [];
    Element.prototype.scrollIntoView = function (this: Element) {
      scrolled.push(this);
    };
    const { container } = render(
      <>
        <SettingRow label="Section" control={(id) => <input id={id} />} />
        <SettingRow label="Engine" control={(id) => <input id={id} />} />
      </>,
    );

    revealSetting(container, ["Engine address", "Engine", "Section"]);

    await waitFor(() => expect(scrolled).toHaveLength(1));
    expect(scrolled[0]).toContainElement(screen.getByLabelText("Engine"));
    expect(document.activeElement).toBe(document.body);
  });
});
