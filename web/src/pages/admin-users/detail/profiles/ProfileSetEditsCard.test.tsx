// @vitest-environment jsdom
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { AdminUser } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import type { AdminProfileSetEdit } from "@/hooks/queries/admin/userProfiles";
import { ProfileSetEditsCard } from "./ProfileSetEditsCard";

type Outcome = { wake_queued: boolean; applied: boolean } | Error;
type MutateOptions = { onSuccess?: (r: unknown) => void; onError?: (e: unknown) => void };

const mocks = vi.hoisted(() => ({
  edits: [] as AdminProfileSetEdit[],
  outcome: { wake_queued: false, applied: true } as Outcome,
  cleared: [] as unknown[],
}));

vi.mock("@/hooks/queries/admin/userProfiles", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/queries/admin/userProfiles")>();
  const settle = (opts?: MutateOptions) => {
    if (mocks.outcome instanceof Error) opts?.onError?.(mocks.outcome);
    else opts?.onSuccess?.(mocks.outcome);
  };
  const idle = { isPending: false, mutate: vi.fn() };
  return {
    profileSetEditRefusal: actual.profileSetEditRefusal,
    useAdminUserProfileSetEdits: () => ({ isPending: false, isError: false, data: mocks.edits }),
    useClearAdminUserProfileSetEdit: () => ({
      isPending: false,
      mutate: (target: unknown, opts?: MutateOptions) => {
        mocks.cleared.push(target);
        settle(opts);
      },
    }),
    useDismissAdminUserProfileSetEdit: () => ({
      isPending: false,
      mutate: (_target: unknown, opts?: MutateOptions) => settle(opts),
    }),
    useAdminUserProfile: () => ({ data: undefined }),
    useCreateAdminUserProfile: () => idle,
    useUpdateAdminUserProfile: () => idle,
    useDeleteAdminUserProfile: () => idle,
  };
});
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUserCapabilities: () => ({ data: { profile_management: true, profile_set_edits: true } }),
  useAdminUsers: () => ({ isSuccess: true }),
}));
vi.mock("@/hooks/queries/admin/userActivity", () => ({
  useAdminUserProfileActivity: () => ({
    data: [
      {
        id: "p-main",
        name: "sam",
        is_primary: true,
        is_child: false,
        has_pin: false,
        last_seen_at: null,
      },
      {
        id: "p-kid",
        sync_id: "0f8fad5b-d9cb-469f-a165-70867728950e",
        name: "Kiddo",
        is_primary: false,
        is_child: true,
        has_pin: true,
        last_seen_at: null,
      },
    ],
  }),
  useAdminUserLiveSessions: () => ({ data: [] }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({ useAdminLibraries: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: () => ({ data: [] }),
  useAvatarCategories: () => [],
  useCreateProfile: () => ({}),
  useUpdateProfile: () => ({}),
  useUploadProfileAvatar: () => ({}),
  useDeleteProfileAvatar: () => ({}),
}));
vi.mock("@/hooks/queries/titleAllowances", () => ({ useCanManageTitleAllowances: () => false }));
vi.mock("@/components/profiles/useProfileRequestPermissions", () => ({
  useProfileRequestPermissions: () => ({
    section: null,
    isSaving: false,
    save: () => Promise.resolve(true),
  }),
}));
vi.mock("@/hooks/useAuth", () => ({
  useOptionalAuth: () => ({ isImpersonating: false }),
}));

const user = {
  id: 2,
  username: "sam",
  effective_policy: { max_profiles: 5, library_ids: null },
} as unknown as AdminUser;

function edit(extra: Partial<AdminProfileSetEdit>): AdminProfileSetEdit {
  return {
    kind: "override",
    sync_id: "0f8fad5b-d9cb-469f-a165-70867728950e",
    profile_id: "p-kid",
    profile_name: "Kiddo",
    field: "max_content_rating",
    by: "owner",
    actor: { id: "1", username: "admin" },
    at: "2026-11-25T03:50:00.000Z",
    value: "G",
    inherited: false,
    set_value: "PG",
    set_resets: false,
    clear_applies: true,
    replaced_owner: false,
    etag: '"pso1-shown"',
    ...extra,
  } as AdminProfileSetEdit;
}

beforeEach(() => {
  mocks.edits = [];
  mocks.outcome = { wake_queued: false, applied: true };
  mocks.cleared = [];
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

async function openClear(name: RegExp) {
  await userEvent.click(screen.getByRole("button", { name }));
  return screen.getByRole("alertdialog");
}

// After a stale refusal the owner opens the refreshed record and clears
// again: that clear names the refreshed record's etag, never "*".
it("clears again with the refreshed record's etag after a stale refusal", async () => {
  mocks.edits = [edit({ etag: '"pso1-old"' } as never)];
  mocks.outcome = new V2ProblemError("clearAdminUserProfileOverride", {
    type: "https://siloserver.org/docs/api/v2/problems/precondition_failed",
    title: "Precondition failed",
    status: 412,
  } as never);
  const view = render(<ProfileSetEditsCard user={user} manage />);
  let dialog = await openClear(/Clear the change to Content rating limit on Kiddo/);
  await userEvent.click(within(dialog).getByRole("button", { name: "Clear" }));
  mocks.edits = [edit({ set_value: "R", etag: '"pso1-new"' } as never)];
  mocks.outcome = { wake_queued: false, applied: true };
  view.rerender(<ProfileSetEditsCard user={user} manage />);
  dialog = await openClear(/Clear the change to Content rating limit on Kiddo/);
  expect(within(dialog).getByText(/goes back to R, the value from their app/)).toBeInTheDocument();
  await userEvent.click(within(dialog).getByRole("button", { name: "Clear" }));
  expect(mocks.cleared).toEqual([
    { kind: "override", profileId: "p-kid", field: "max_content_rating", etag: '"pso1-old"' },
    { kind: "override", profileId: "p-kid", field: "max_content_rating", etag: '"pso1-new"' },
  ]);
});
