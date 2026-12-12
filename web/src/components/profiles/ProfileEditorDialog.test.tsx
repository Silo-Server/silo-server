/**
 * The profile editor's tag limit: a profile hides the titles that carry the
 * custom tags picked under "Hide titles with tags", and turning the switch off
 * clears the limit on save.
 */
import { fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { beforeEach, describe, expect, it, vi } from "vitest";

import type { Profile } from "@/api/types";
import { ProfileEditorDialog } from "@/components/profiles/ProfileEditorDialog";
import { installV2Recorder, v2Recorder, type RecordedCall } from "@/test/v2Recorder";

vi.mock("@/api/v2/request", async () => (await import("@/test/v2Recorder")).mockV2Request());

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

function show(
  profile: Profile | null,
  tags = [
    { tag: "Gore", title_count: 11 },
    { tag: "Scary", title_count: 1 },
  ],
) {
  v2Recorder.answer("GET /api/v2/catalog/custom-tags", { items: tags });
  v2Recorder.answer("PATCH /api/v2/profiles/{id}", (call: RecordedCall) => ({
    ...profile,
    ...(call.body as object),
  }));
  render(
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <ProfileEditorDialog
        open
        profile={profile}
        createsPrimary={profile === null}
        libraries={[]}
        excludedTagsSupported
        onOpenChange={() => {}}
      />
    </QueryClientProvider>,
  );
}

const save = () => fireEvent.click(screen.getByRole("button", { name: "Save profile" }));
const sentTags = () =>
  (v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")[0]?.body as { excluded_tags?: string[] })
    ?.excluded_tags;

describe("ProfileEditorDialog excluded tags", () => {
  it("does not request profile-scoped tags before the household has a profile", () => {
    show(null);
    expect(v2Recorder.callsOf("GET /api/v2/catalog/custom-tags")).toHaveLength(0);
  });

  it("does not replace another editor's exclusions when saving a rename", async () => {
    show(kid);
    fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Junior" } });
    save();
    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")).toHaveLength(1),
    );
    expect(sentTags()).toBeUndefined();
  });

  it("saves the picked tags, and asks for one before saving none", async () => {
    show(kid);
    fireEvent.click(await screen.findByRole("switch", { name: "Hide titles with tags" }));
    save();
    expect(await screen.findByText("Choose at least one tag.")).toBeInTheDocument();
    expect(v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")).toHaveLength(0);

    fireEvent.focus(screen.getByRole("combobox", { name: "Search tags" }));
    fireEvent.click(await screen.findByRole("option", { name: "Gore, 11 titles" }));
    save();

    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")).toHaveLength(1),
    );
    expect(sentTags()).toEqual(["Gore"]);
  });

  it("keeps the switch after the last tag is removed and no title carries one", async () => {
    show({ ...kid, excluded_tags: ["Gore"] }, []);
    fireEvent.click(await screen.findByRole("button", { name: "Remove Gore" }));
    const toggle = screen.getByRole("switch", { name: "Hide titles with tags" });
    fireEvent.click(toggle);
    save();

    await vi.waitFor(() =>
      expect(v2Recorder.callsOf("PATCH /api/v2/profiles/{id}")).toHaveLength(1),
    );
    expect(sentTags()).toEqual([]);
  });

  it("explains where tags come from when no title has one", async () => {
    show(kid, []);
    expect(await screen.findByText(/No titles have custom tags yet/)).toBeInTheDocument();
    expect(screen.queryByRole("switch", { name: "Hide titles with tags" })).not.toBeInTheDocument();
  });
});
