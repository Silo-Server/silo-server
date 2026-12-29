import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import { useSettingsForm } from "@/hooks/useSettingsForm";

import { MediaLanguages } from "./MediaLanguages";
import { METADATA_LANGUAGE_KEYS } from "./questionKeys";

window.HTMLElement.prototype.hasPointerCapture ??= () => false;
window.HTMLElement.prototype.setPointerCapture ??= () => {};
window.HTMLElement.prototype.releasePointerCapture ??= () => {};
window.HTMLElement.prototype.scrollIntoView ??= () => {};

const stored = vi.hoisted(() => ({ current: {} as Record<string, string> }));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: stored.current, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({ data: { configured: [], managed_by_env: [] } }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useAdminProfileMetadataLanguages: () => ({ data: { languages: [] }, isLoading: false }),
}));

vi.stubGlobal(
  "ResizeObserver",
  class {
    observe() {}
    unobserve() {}
    disconnect() {}
  },
);

function Harness() {
  const form = useSettingsForm({ keys: METADATA_LANGUAGE_KEYS });
  const staged = Object.fromEntries(form.dirtyKeys.map((key) => [key, form.getValue(key)]));
  return (
    <>
      <MediaLanguages form={form} disabled={false} />
      <output data-testid="staged">{JSON.stringify(staged)}</output>
    </>
  );
}

const staged = () =>
  JSON.parse(screen.getByTestId("staged").textContent!) as Record<string, string>;

beforeEach(() => {
  stored.current = {
    "metadata.fallback_language": "en",
    "metadata.saved_languages": "",
  };
});

it("stays closed by default and stages fallback and saved metadata languages once opened", async () => {
  render(<Harness />);
  const toggle = screen.getByRole("button", { name: "Other languages" });
  expect(toggle).toHaveAttribute("aria-expanded", "false");
  expect(screen.queryByText("Fallback metadata language")).toBeNull();

  await userEvent.click(toggle);
  expect(toggle).toHaveAttribute("aria-expanded", "true");
  expect(screen.getByText("Fallback metadata language")).toBeInTheDocument();
  expect(screen.getByText("Titles and descriptions in other languages")).toBeInTheDocument();

  const triggers = screen.getAllByRole("combobox");
  // Fallback language select -> Original language
  await userEvent.click(triggers[0]!);
  await userEvent.click(await screen.findByRole("option", { name: "Original language" }));
  // Saved languages select -> All languages
  await userEvent.click(triggers[1]!);
  await userEvent.click(await screen.findByRole("option", { name: "All languages" }));

  expect(staged()).toEqual({
    "metadata.fallback_language": "original",
    "metadata.saved_languages": "all",
  });
});
