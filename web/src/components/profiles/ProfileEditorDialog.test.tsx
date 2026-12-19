/**
 * The profile editor's tag limit: a profile hides the titles that carry the
 * custom tags chosen under "Hide titles with tags". The tags titles carry are
 * listed as a profile, so with none acting (household setup can run before
 * one is) the field takes typed tags and lists none.
 */
import { fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Profile } from "@/api/types";
import { ProfileEditorDialog } from "@/components/profiles/ProfileEditorDialog";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());

let actingProfile: Pick<Profile, "id"> | null = null;
vi.mock("@/hooks/useAuth", async () => ({
  ...(await vi.importActual<typeof import("@/hooks/useAuth")>("@/hooks/useAuth")),
  useOptionalAuth: () => ({ profile: actingProfile }),
}));

installV2Recorder();

class NoResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}
beforeEach(() => vi.stubGlobal("ResizeObserver", NoResizeObserver));

const kid = {
  id: "kid",
  name: "Kid",
  avatar: "",
  has_pin: false,
  is_child: true,
  is_primary: false,
  max_content_rating: "",
  library_restrictions_enabled: false,
  allowed_library_ids: [],
  max_playback_quality: "",
  excluded_tags: [],
} as unknown as Profile;

function show(acting: Pick<Profile, "id"> | null) {
  actingProfile = acting;
  v2Recorder.answer("GET /api/v2/catalog/custom-tags", {
    items: [
      { tag: "gore", title_count: 11 },
      { tag: "scary", title_count: 1 },
    ],
  });
  v2Recorder.answer("PATCH /api/v2/profiles/{id}", (call: RecordedCall) => ({
    ...kid,
    ...(call.body as object),
  }));
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <ProfileEditorDialog
        open
        profile={kid}
        libraries={[]}
        excludedTagsSupported
        onOpenChange={() => {}}
      />
    </QueryClientProvider>,
  );
  fireEvent.click(screen.getByRole("switch", { name: "Hide titles with tags" }));
  return screen.getByRole("combobox", { name: "Hide titles with tags" });
}

const save = () => fireEvent.click(screen.getByRole("button", { name: "Save profile" }));
const savedTags = async () => {
  await vi.waitFor(() => expect(v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")).toHaveLength(1));
  return (
    v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")[0]?.body as { excluded_tags?: string[] }
  ).excluded_tags;
};

describe("ProfileEditorDialog excluded tags", () => {
  it("saves the picked tags, and asks for one before saving none", async () => {
    const field = show({ id: "owner" });
    save();
    expect(await screen.findByText("Choose at least one tag.")).toBeInTheDocument();
    expect(v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")).toHaveLength(0);

    fireEvent.focus(field);
    fireEvent.click(await screen.findByRole("option", { name: "gore" }));
    save();
    expect(await savedTags()).toEqual(["gore"]);
  });

  it("takes typed tags without asking for the list while no profile is acting", async () => {
    const field = show(null);
    fireEvent.change(field, { target: { value: "Gore" } });
    fireEvent.keyDown(field, { key: "Enter" });
    save();
    expect(await savedTags()).toEqual(["gore"]);
    expect(v2Recorder.callsOf("GET /api/v2/catalog/custom-tags")).toHaveLength(0);
  });
});
