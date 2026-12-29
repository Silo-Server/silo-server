import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, expect, it, vi } from "vitest";

import type { AdminBackupList, getAdminBackupCapabilities } from "@/api/v2/adminBackups";
import { useSettingsForm } from "@/hooks/useSettingsForm";

import { BackupsScreen } from "./BackupsScreen";
import { QUESTION_KEYS } from "./questionKeys";

type AdminBackupCapabilities = Awaited<ReturnType<typeof getAdminBackupCapabilities>>;

const DEFAULT_LIST = {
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

const DEFAULT_CAPABILITIES = {
  state: "available",
  allowed: true,
  destinations: ["default", "s3"],
  download: true,
  encryption: true,
  revision: "1",
  selective_restore: true,
  upload: true,
  max_upload_bytes: 1024,
} as unknown as AdminBackupCapabilities;

const server = vi.hoisted(() => ({
  settings: {} as Record<string, string>,
  sensitive: [] as string[],
  capabilities: null as unknown as AdminBackupCapabilities,
  backups: null as unknown as AdminBackupList,
  acknowledge: vi.fn(),
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: server.settings, isLoading: false, refetch: vi.fn() }),
  useAdminSensitiveStatus: () => ({
    data: { configured: server.sensitive, managed_by_env: [] },
  }),
  useUpdateServerSettings: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/backups", () => ({
  useAdminBackupCapabilities: () => ({
    data: server.capabilities,
    isPending: false,
    isError: false,
    refetch: vi.fn(),
  }),
  useAdminBackups: () => ({
    data: server.backups,
    isPending: false,
    isError: false,
    refetch: vi.fn(),
  }),
  useTestAdminBackupS3: () => ({ mutate: vi.fn(), isPending: false }),
  useAcknowledgeAdminBackupKey: () => ({
    mutate: (check: string, opts?: { onSuccess?: () => void }) => {
      server.acknowledge(check);
      opts?.onSuccess?.();
    },
    mutateAsync: vi.fn(),
    isPending: false,
  }),
}));
vi.mock("./SetupFrame", async (original) => ({
  ...(await original<typeof import("./SetupFrame")>()),
  SetupPage: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
}));

vi.stubGlobal(
  "ResizeObserver",
  class {
    observe() {}
    unobserve() {}
    disconnect() {}
  },
);

const onDone = vi.fn();

function Screen() {
  const form = useSettingsForm({ keys: QUESTION_KEYS });
  const staged = Object.fromEntries(form.dirtyKeys.map((key) => [key, form.getValue(key)]));
  return (
    <QueryClientProvider client={new QueryClient()}>
      <BackupsScreen form={form} onBack={() => {}} onDone={onDone} />
      <output data-testid="staged">{JSON.stringify(staged)}</output>
    </QueryClientProvider>
  );
}

const staged = () =>
  JSON.parse(screen.getByTestId("staged").textContent!) as Record<string, string>;

beforeEach(() => {
  onDone.mockReset();
  server.acknowledge.mockReset();
  server.sensitive = [];
  server.settings = {
    "backup.enabled": "true",
    "backup.destination": "default",
    "s3.private_bucket": "",
    "backup.s3.endpoint": "",
    "backup.s3.bucket": "",
  };
  server.capabilities = { ...DEFAULT_CAPABILITIES };
  server.backups = { ...DEFAULT_LIST };
});

it("keeps nightly backups on by default and stages turning them off", async () => {
  render(<Screen />);
  const toggle = screen.getByRole("switch", { name: "Nightly backups" });
  expect(toggle).toBeChecked();
  expect(screen.getByRole("radio", { name: "On this server" })).toBeChecked();

  await userEvent.click(toggle);
  expect(screen.queryByRole("radio", { name: "On this server" })).toBeNull();
  await userEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(onDone).toHaveBeenCalled();
  expect(staged()).toEqual({ "backup.enabled": "false" });
});

it("opens the S3 setup dialog when choosing a separate S3 bucket for the first time", async () => {
  render(<Screen />);
  await userEvent.click(screen.getByRole("radio", { name: "In a separate S3 bucket" }));
  expect(
    await screen.findByRole("heading", { name: "Keep backups in an S3 bucket" }),
  ).toBeInTheDocument();
  expect(staged()).toEqual({});
});

it("asks to confirm SECRET_KEY when backups target an unconfirmed private S3 bucket", async () => {
  server.settings = { ...server.settings, "s3.private_bucket": "my-private-bucket" };
  server.backups = { ...server.backups, encrypted: true, key_confirmed: false };
  render(<Screen />);
  expect(screen.getByRole("radio", { name: "In the private bucket" })).toBeChecked();
  expect(screen.getByText(/Backups to this bucket are paused/)).toBeInTheDocument();

  await userEvent.click(screen.getByRole("button", { name: "Confirm SECRET_KEY" }));
  expect(
    await screen.findByRole("heading", { name: "Confirm the SECRET_KEY" }),
  ).toBeInTheDocument();
  await userEvent.click(screen.getByRole("checkbox"));
  const confirmButtons = screen.getAllByRole("button", { name: "Confirm SECRET_KEY" });
  await userEvent.click(confirmButtons[confirmButtons.length - 1]!);
  expect(server.acknowledge).toHaveBeenCalledWith("a1b2-c3d4-e5f6-7890");
});

it("shows key confirmed state once SECRET_KEY is confirmed for S3 backups", () => {
  server.settings = {
    ...server.settings,
    "backup.destination": "s3",
    "backup.s3.endpoint": "https://s3.example.com",
    "backup.s3.bucket": "silo-backups",
  };
  server.backups = {
    ...server.backups,
    destination: "s3",
    encrypted: true,
    key_confirmed: true,
  };
  render(<Screen />);
  expect(screen.getByRole("radio", { name: "In a separate S3 bucket" })).toBeChecked();
  expect(screen.getByText(/silo-backups/)).toBeInTheDocument();
  expect(screen.getByText("Key confirmed")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Confirm SECRET_KEY" })).toBeNull();
});
