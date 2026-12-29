// @vitest-environment jsdom
import { cleanup, render, waitFor } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, expect, it, vi } from "vitest";

import { SaveBar } from "@/components/SaveBar";
import { Toaster } from "@/components/ui/sonner";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  document.documentElement.removeAttribute("style");
});

const clearance = () => document.documentElement.style.getPropertyValue("--toast-clearance");

// Dropping either half puts "Saved" back on top of the Save button.
it("keeps messages above a save bar while it shows, and above it still when a player lifts it", async () => {
  let top = window.innerHeight - 80;
  vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(
    () => ({ top, height: 56 }) as DOMRect,
  );
  const page = (dirty: number) => (
    <>
      <Toaster />
      <SaveBar
        placement="page"
        dirtyCount={dirty}
        isSaving={false}
        onSave={() => {}}
        onDiscard={() => {}}
      />
    </>
  );
  const view = render(page(1));
  expect(clearance()).toBe("80px");
  // What is published is what the messages are placed by.
  toast("Saved");
  await waitFor(() =>
    expect(
      document
        .querySelector<HTMLElement>("[data-sonner-toaster]")
        ?.style.getPropertyValue("--offset-bottom"),
    ).toContain("var(--toast-clearance"),
  );

  // A player bar publishes its height on the root: the save bar moves, at the same size.
  top = window.innerHeight - 160;
  document.documentElement.style.setProperty("--watch-bar-height", "80px");
  await waitFor(() => expect(clearance()).toBe("160px"));

  view.rerender(page(0));
  expect(clearance()).toBe("");
});
