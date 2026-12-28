import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { beforeEach, expect, it, vi } from "vitest";

import type { useSettingsForm } from "@/hooks/useSettingsForm";
import type { PublicUrlStatus } from "@/hooks/queries/admin/publicUrl";
import { ServerStep } from "@/pages/setup-wizard/steps/ServerStep";

import { PublicUrlFields } from "./PublicUrlFields";

const PRIVATE = "http://192.168.1.20:8080";
const mocks = vi.hoisted(() => ({ status: vi.fn(), read: vi.fn(), form: vi.fn() }));
vi.mock("@/hooks/queries/admin/publicUrl", () => ({
  usePublicUrlStatus: (address: string) => ({ data: mocks.status(address) }),
  checkPublicUrl: (address: string) => mocks.read(address),
}));
vi.mock("@/hooks/useSettingsForm", () => ({ useSettingsForm: () => mocks.form() }));
vi.mock("@/pages/setup-wizard/WizardContext", () => ({
  useWizardContext: () => ({ markDone: vi.fn(), setSummary: vi.fn() }),
}));

function form(values: Record<string, string>) {
  const setValue = vi.fn();
  const fake = {
    loaded: true,
    isPending: false,
    dirtyCount: 0,
    isSaving: false,
    getValue: (key: string) => values[key] ?? "",
    getPersistedValue: (key: string) => values[key] ?? "",
    isDirty: () => false,
    envVar: () => undefined,
    setValue,
  };
  return { fake: fake as unknown as ReturnType<typeof useSettingsForm>, setValue };
}

const answer = (reach: PublicUrlStatus["reach"], links_available: boolean) => (address: string) =>
  ({ address, reach, links_available, confirmed: false }) as PublicUrlStatus;

beforeEach(() => vi.clearAllMocks());

it("holds a private address until the admin confirms that address", async () => {
  mocks.status.mockImplementation(answer("private", false));
  const { fake, setValue } = form({
    "server.public_url": `${PRIVATE}/`,
    "server.public_url_private_confirmed": "http://192.168.1.21:8080",
  });
  render(<PublicUrlFields form={fake} label="Public URL" />);
  expect(screen.getByText(/until you confirm/)).toBeInTheDocument();
  const toggle = screen.getByRole("switch", { name: /Everyone uses this network/ });
  expect(toggle).not.toBeChecked();
  await userEvent.click(toggle);
  expect(setValue).toHaveBeenCalledWith("server.public_url_private_confirmed", PRIVATE);
});

it("offers no confirmation for an address only the server can open", () => {
  mocks.status.mockImplementation(answer("this_machine", false));
  render(
    <PublicUrlFields
      form={form({ "server.public_url": "http://localhost:8080" }).fake}
      label="Public URL"
    />,
  );
  expect(screen.getByText(/Only the server itself can open this address/)).toBeInTheDocument();
  expect(screen.queryByRole("switch")).not.toBeInTheDocument();
});

it.each([
  ["private", false],
  ["this_machine", false],
  ["public", true],
] as const)("setup suggests a %s browser address: %s", async (reach, suggested) => {
  const { fake, setValue } = form({});
  mocks.form.mockReturnValue(fake);
  const answered = Promise.resolve(answer(reach, suggested)(window.location.origin));
  mocks.read.mockReturnValue(answered);
  render(<ServerStep />);
  await waitFor(() => expect(mocks.read).toHaveBeenCalledWith(window.location.origin));
  await answered;
  if (suggested) expect(setValue).toHaveBeenCalledWith("server.public_url", window.location.origin);
  else expect(setValue).not.toHaveBeenCalled();
});

it("drops an unsaved confirmation when the address changes", async () => {
  mocks.status.mockImplementation(answer("private", true));
  const saved: Record<string, string> = { "server.public_url": PRIVATE };
  function Harness() {
    const [draft, setDraft] = useState<Record<string, string>>({});
    const fake = {
      ...form(saved).fake,
      getValue: (key: string) => draft[key] ?? saved[key] ?? "",
      isDirty: (key: string) => key in draft,
      setValue: (key: string, value: string) => setDraft((d) => ({ ...d, [key]: value })),
      resetValue: (key: string) =>
        setDraft((d) => Object.fromEntries(Object.entries(d).filter(([k]) => k !== key))),
    } as unknown as ReturnType<typeof useSettingsForm>;
    return (
      <>
        <PublicUrlFields form={fake} label="Public URL" />
        <output>{JSON.stringify(draft)}</output>
      </>
    );
  }
  render(<Harness />);
  const edit = (value: string) =>
    fireEvent.change(screen.getByLabelText("Public URL"), { target: { value } });
  const confirm = () => screen.findByRole("switch", { name: /Everyone uses this network/ });
  const draft = () => JSON.parse(screen.getByRole("status").textContent);

  edit("http://192.168.1.21:8080");
  await userEvent.click(await confirm());
  expect(draft()).toHaveProperty(["server.public_url_private_confirmed"]);
  edit(PRIVATE);
  expect(draft()).not.toHaveProperty(["server.public_url_private_confirmed"]);

  await userEvent.click(await confirm());
  edit("");
  expect(draft()).not.toHaveProperty(["server.public_url_private_confirmed"]);
});
