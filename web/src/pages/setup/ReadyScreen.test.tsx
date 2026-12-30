import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { beforeEach, expect, it, vi } from "vitest";

import type { AdminBackupList } from "@/api/v2/adminBackups";

import { ReadyScreen } from "./ReadyScreen";
import * as webAddress from "./webAddress";

const state = vi.hoisted(() => ({
  settings: {} as Record<string, string>,
  backups: undefined as AdminBackupList | undefined,
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: state.settings, isError: false, refetch: vi.fn() }),
}));
vi.mock("@/hooks/queries/admin/backups", () => ({
  useAdminBackups: () => ({ data: state.backups }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: [] }),
  useScanLibrary: () => ({ mutate: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/scans", () => ({
  useActiveScans: () => ({ data: [] }),
}));
vi.mock("@/hooks/queries/admin/system", () => ({
  useHWAccelDetection: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/appKeySession", () => ({
  useAppKeyCapability: () => ({ data: { enabled: false } }),
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ profile: { id: "main" } }),
}));
vi.mock("@/components/realtimeEventsContext", () => ({
  useEventChannel: () => {},
}));
vi.mock("./useFolderWatch", () => ({
  useWatchedLibraries: () => new Map(),
}));
vi.mock("./SetupFrame", async (original) => ({
  ...(await original<typeof import("./SetupFrame")>()),
  SetupPage: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

function renderReady() {
  return render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <ReadyScreen />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  state.settings = {
    "setup.completed": "true",
    "server.public_url": "",
    "server.local_url": "",
    "backup.enabled": "true",
  };
  state.backups = {
    enabled: true,
    keep: 7,
    destination: "default",
    destination_available: true,
    encrypted: false,
    key_confirmed: false,
    key_check: "a1b2-c3d4-e5f6-7890",
    server_id: "srv-1",
    other_server_ids: [],
    busy: false,
    warnings: [],
    items: [],
  } as unknown as AdminBackupList;
});

it("links to Backups when encrypted S3 backups are waiting on SECRET_KEY confirmation", () => {
  state.backups = { ...state.backups!, encrypted: true, key_confirmed: false };
  renderReady();
  const link = screen.getByRole("link", { name: /Confirm your backup key/ });
  expect(link).toHaveAttribute("href", "/admin/backups");
});

it("hides the backup key link once confirmed or when backups are turned off", () => {
  state.backups = { ...state.backups!, encrypted: true, key_confirmed: true };
  const { rerender } = renderReady();
  expect(screen.queryByRole("link", { name: /Confirm your backup key/ })).toBeNull();

  state.backups = { ...state.backups!, encrypted: true, key_confirmed: false };
  state.settings = { ...state.settings, "backup.enabled": "false" };
  rerender(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>
        <ReadyScreen />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  expect(screen.queryByRole("link", { name: /Confirm your backup key/ })).toBeNull();
});

it("shows the configured local network address as At home alongside the public address", () => {
  const spy = vi.spyOn(webAddress, "currentLocation").mockReturnValue({
    protocol: "https:",
    hostname: "silo.example.com",
    port: "",
    origin: "https://silo.example.com",
  });
  state.settings = {
    ...state.settings,
    "server.public_url": "https://silo.example.com",
    "server.local_url": "http://192.168.1.20:8090",
  };
  try {
    renderReady();
    expect(screen.getByText("At home")).toBeInTheDocument();
    expect(screen.getByText("http://192.168.1.20:8090")).toBeInTheDocument();
    expect(screen.getByText("Away from home")).toBeInTheDocument();
    expect(screen.getByText("https://silo.example.com")).toBeInTheDocument();
  } finally {
    spy.mockRestore();
  }
});

it("does not list the same address twice when public and local URLs match", () => {
  const spy = vi.spyOn(webAddress, "currentLocation").mockReturnValue({
    protocol: "http:",
    hostname: "192.168.1.20",
    port: "8090",
    origin: "http://192.168.1.20:8090",
  });
  state.settings = {
    ...state.settings,
    "server.public_url": "http://192.168.1.20:8090",
    "server.local_url": "http://192.168.1.20:8090",
  };
  try {
    renderReady();
    expect(screen.getAllByText("http://192.168.1.20:8090")).toHaveLength(1);
    expect(screen.queryByText("Away from home")).toBeNull();
  } finally {
    spy.mockRestore();
  }
});
