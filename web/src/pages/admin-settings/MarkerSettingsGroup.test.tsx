import { render, screen, within } from "@testing-library/react";
import type { ComponentProps } from "react";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";

import { MarkerSettingsGroup } from "./MarkerSettingsGroup";
import { fakeSettingsForm } from "./settingsForm.test-support";

const provider = (display_name: string, is_submitter: boolean, contribute_enabled: boolean) => ({
  provider: display_name,
  display_name,
  is_submitter,
  contribute_enabled,
});
const providers = [
  provider("Allowed", true, true),
  provider("Not allowed", true, false),
  provider("Lookup only", false, true),
];
const query = vi.hoisted(() => ({ isError: false }));

vi.mock("@/hooks/queries/admin/markers", () => ({
  useAdminMarkerCapabilities: () => ({ data: undefined }),
  useMarkerProviders: () => ({ data: { providers }, isPending: false, isError: query.isError }),
}));
vi.mock("./MarkerTasksCard", () => ({ MarkerTasksCard: () => null }));

function renderOff() {
  const form = fakeSettingsForm({ "markers.mode": "off" }) as unknown as ComponentProps<
    typeof MarkerSettingsGroup
  >["form"];
  render(
    <MemoryRouter>
      <MarkerSettingsGroup form={form} restartKeys={{ has: () => false }} />
    </MemoryRouter>,
  );
  return screen.getByRole("combobox", { name: "Marker source" });
}

// Off looks like it also stops sharing, which each provider's own switch controls.
it("says with the Off choice which providers can still receive markers", () => {
  query.isError = false;
  expect(renderOff()).toHaveAccessibleDescription(/You allow sharing with Allowed, so Silo can/);
  const note = screen.getByText(/You allow sharing with/);
  expect(within(note).getByRole("link", { name: "Marker providers" })).toHaveAttribute(
    "href",
    "/admin/settings/providers",
  );
});

it("names no provider when the list could not be read again", () => {
  query.isError = true;
  expect(renderOff()).toHaveAccessibleDescription(/If you allow sharing with a provider/);
});
