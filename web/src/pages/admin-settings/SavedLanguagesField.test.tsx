import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { describe, expect, it, vi } from "vitest";

import { SavedLanguagesField } from "./SavedLanguagesField";

window.HTMLElement.prototype.hasPointerCapture ??= () => false;
window.HTMLElement.prototype.setPointerCapture ??= () => {};
window.HTMLElement.prototype.releasePointerCapture ??= () => {};
window.HTMLElement.prototype.scrollIntoView ??= () => {};

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminProfileMetadataLanguages: () => ({ data: { languages: ["pt-BR", "fr"] } }),
}));

function Form({ saved, onValue }: { saved: string; onValue: (value: string) => void }) {
  const [value, setValue] = useState(saved);
  return (
    <SavedLanguagesField
      value={value}
      persistedValue={saved}
      onChange={(next) => {
        setValue(next);
        onValue(next);
      }}
    />
  );
}

async function choose(option: string) {
  await userEvent.click(
    screen.getByRole("combobox", { name: "Titles and descriptions in other languages" }),
  );
  await userEvent.click(await screen.findByRole("option", { name: option }));
}

describe("SavedLanguagesField", () => {
  it("starts from the languages profiles use and keeps the picker while it is empty", async () => {
    const onValue = vi.fn();
    render(<Form saved="" onValue={onValue} />);

    await choose("Selected languages");
    expect(onValue).toHaveBeenLastCalledWith("fr,pt-BR");

    await userEvent.click(screen.getByRole("combobox", { name: "Languages to save" }));
    await userEvent.click(screen.getByRole("option", { name: "Clear all" }));
    expect(onValue).toHaveBeenLastCalledWith("");
    expect(screen.getByText(/Choose at least one language/)).toBeInTheDocument();

    await userEvent.click(screen.getByRole("option", { name: "Dutch" }));
    expect(onValue).toHaveBeenLastCalledWith("nl");
  });

  it("brings back the saved list after looking at another option", async () => {
    const onValue = vi.fn();
    render(<Form saved="ar,es" onValue={onValue} />);

    await choose("All languages");
    expect(onValue).toHaveBeenLastCalledWith("all");
    expect(screen.queryByRole("combobox", { name: "Languages to save" })).toBeNull();

    await choose("Selected languages");
    expect(onValue).toHaveBeenLastCalledWith("ar,es");
  });
});
