import { act, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { setProfileId } from "@/api/client";
import { installPolicyStorageMocks } from "@/pages/admin-policy/policyTestUtils";
import { requestKeys } from "./keys";
import {
  click,
  label,
  mutationsSettled,
  newClient,
  renderSeason,
  stubServer,
} from "./seasonRequest.test-support";

describe("useSeasonRequest following", () => {
  beforeEach(() => {
    installPolicyStorageMocks();
    setProfileId("p-owner");
  });
  afterEach(() => vi.unstubAllGlobals());

  it("does not let a background read, started before a follow answered, release the chip", async () => {
    const server = stubServer({ "season-2": "others" });
    const queryClient = newClient();
    const { result, rendered } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    server.follows.hang = true;
    click(result.current);
    await waitFor(() => expect(server.count("PUT follow")).toBe(1));
    // The season refreshes in the background before the follow is written.
    server.hangNext.add("season-2");
    act(() => {
      void queryClient.refetchQueries({
        queryKey: requestKeys.seasonState("series-1", "season-2"),
      });
    });
    await waitFor(() => expect(server.count("GET season-2")).toBe(2));
    const answered = rendered.length;
    // The follow is written; the refresh answers after it with what it read before.
    act(() => server.releaseFirstHung());
    await waitFor(() => expect(server.count("GET season-2")).toBe(3));
    act(() => server.releaseHung());
    await mutationsSettled(queryClient);
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    expect(rendered.slice(answered)).not.toContain("follow:false:false");
    queryClient.clear();
  });

  it("sends one follow for a double click", async () => {
    const server = stubServer({ "season-2": "others" });
    const queryClient = newClient();
    const { result } = renderSeason(queryClient, 2);
    await waitFor(() => expect(label(result.current)).toBe("follow:false:false"));
    const state = result.current;
    act(() => {
      if (state.kind !== "followable") return;
      state.toggle();
      state.toggle();
    });
    await waitFor(() => expect(label(result.current)).toBe("follow:true:false"));
    expect(server.count("PUT follow")).toBe(1);
    await mutationsSettled(queryClient);
    queryClient.clear();
  });
});
