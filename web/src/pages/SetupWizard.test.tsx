import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter, Route, Routes, useLocation, useNavigate } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";

import SetupWizard from "./SetupWizard";

const { auth, listProfiles, answers } = vi.hoisted(() => ({
  answers: {} as Record<string, string>,
  auth: {
    user: null as { id: number; role: string } | null,
    profile: null as { id: string; is_primary: boolean } | null,
    loading: false,
    setupLoading: false,
    setupRequired: false,
    selectProfile: vi.fn(),
  },
  listProfiles: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => auth }));
vi.mock("@/hooks/queries/profiles", () => ({ listProfiles }));
vi.mock("@/hooks/useDocumentTitle", () => ({ useDocumentTitle: () => {} }));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: { "setup.completed": "false" } }),
}));
vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => ({
    getValue: (key: string) => answers[key] ?? "",
    envVar: () => undefined,
  }),
}));
vi.mock("./setup/PlaybackScreen", () => ({
  PlaybackScreen: ({
    onDone,
    onUnanswered,
  }: {
    onDone: () => void;
    onUnanswered: (unanswered: boolean) => void;
  }) => (
    <>
      <button onClick={onDone}>Playback</button>
      <button onClick={() => onUnanswered(true)}>Allow downloads</button>
    </>
  ),
}));
vi.mock("./setup/ChoicesScreen", () => ({
  ChoicesScreen: ({ onDone }: { onDone: () => void }) => <button onClick={onDone}>Choices</button>,
}));
vi.mock("./setup/BackupsScreen", () => ({
  BackupsScreen: ({ onDone }: { onDone: () => void }) => <button onClick={onDone}>Backups</button>,
}));
vi.mock("./setup/AIScreen", () => ({ AIScreen: () => <button>AI</button> }));
vi.mock("@/i18n", async (original) => ({
  ...(await original<typeof import("@/i18n")>()),
  useAdminMessages: () => true,
}));

function Address() {
  const { pathname, search } = useLocation();
  return <p data-testid="address">{pathname + search}</p>;
}

function Browser() {
  const navigate = useNavigate();
  return (
    <>
      <button onClick={() => void navigate(-1)}>Browser back</button>
      <button onClick={() => void navigate(1)}>Browser forward</button>
    </>
  );
}

function open(address: string) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter initialEntries={[address]}>
        <Browser />
        <Routes>
          <Route path="/setup" element={<SetupWizard />} />
          <Route path="*" element={<Address />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const kid = { id: "kid", is_primary: false, has_pin: false };

beforeEach(() => {
  auth.selectProfile.mockReset();
  auth.profile = kid;
  for (const key of Object.keys(answers)) delete answers[key];
});

it("doesn't move someone who isn't an admin to the account's main profile", async () => {
  auth.user = { id: 2, role: "user" };
  listProfiles.mockResolvedValue({ profiles: [kid, { ...kid, id: "main", is_primary: true }] });
  open("/setup");
  expect((await screen.findByTestId("address")).textContent).toBe("/profiles");
  expect(listProfiles).not.toHaveBeenCalled();
  expect(auth.selectProfile).not.toHaveBeenCalled();
});

it("comes back to the same step after the main profile's PIN", async () => {
  auth.user = { id: 1, role: "admin" };
  listProfiles.mockResolvedValue({
    profiles: [kid, { id: "main", is_primary: true, has_pin: true }],
  });
  open("/setup?step=choices");
  expect((await screen.findByTestId("address")).textContent).toBe(
    `/profiles?redirect=${encodeURIComponent("/setup?step=choices")}`,
  );
});

it("doesn't reach the last screen past unanswered or refused questions", async () => {
  auth.user = { id: 1, role: "admin" };
  auth.profile = { id: "main", is_primary: true };
  listProfiles.mockResolvedValue({ profiles: [{ ...kid, id: "main", is_primary: true }] });
  const scrollTo = vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  open("/setup?step=ai");
  const press = (name: string) => userEvent.click(screen.getByRole("button", { name }));
  await screen.findByRole("button", { name: "Playback" });
  await press("Playback");
  // Continue is at the bottom of a long screen; the next one opens at its top.
  expect(scrollTo).toHaveBeenCalledWith(0, 0);
  await press("Choices");
  expect(screen.getByRole("button", { name: "Backups" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Choices" })).toBeNull();
  await press("Backups");
  expect(screen.getByRole("button", { name: "AI" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Backups" })).toBeNull();

  // Forward is not Continue: an address it would refuse can't slip through.
  await press("Browser back");
  await press("Browser back");
  answers["server.public_url"] = "not an address";
  await press("Browser forward");
  expect(screen.getByRole("button", { name: "Choices" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Backups" })).toBeNull();

  // The local network address is origin-only, so one with a path holds on Choices too.
  answers["server.public_url"] = "";
  answers["server.local_url"] = "http://192.168.1.20:8090/silo";
  await press("Browser forward");
  expect(screen.getByRole("button", { name: "Choices" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Backups" })).toBeNull();
});

it("asks a question that came up after Continue was pressed", async () => {
  auth.user = { id: 1, role: "admin" };
  auth.profile = { id: "main", is_primary: true };
  listProfiles.mockResolvedValue({ profiles: [{ ...kid, id: "main", is_primary: true }] });
  answers["server.public_url"] = "";
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  open("/setup?step=playback");
  const press = (name: string) => userEvent.click(screen.getByRole("button", { name }));
  await screen.findByRole("button", { name: "Playback" });
  await press("Playback");
  await press("Browser back");
  await press("Allow downloads");
  await press("Browser forward");
  expect(screen.getByRole("button", { name: "Playback" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Choices" })).toBeNull();
});
