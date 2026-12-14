import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { useRequestOptionPrompt, useRequestPicks } from "./useRequestOptionPrompt";

it("discards a delayed empty offer when the viewer leaves a title instead of placing an order", async () => {
  let resolve!: () => void;
  const delayed = new Promise<void>((done) => {
    resolve = done;
  });
  const send = vi.fn();
  const { result, unmount } = renderHook(() => useRequestOptionPrompt());
  let pending!: Promise<void>;
  act(() => {
    pending = result.current.start({
      title: "Movie",
      load: async () => {
        await delayed;
        return { offer: "", options: [] };
      },
      send,
    });
  });
  unmount();
  resolve();
  await pending;
  expect(send).not.toHaveBeenCalled();
});

it("requires a fresh selection after a stale option, even if the new list is empty", async () => {
  const { V2ProblemError } = await import("@/api/v2/request");
  const load = vi
    .fn()
    .mockResolvedValueOnce({
      offer: "old",
      options: [
        {
          key: "profile",
          default: "one",
          label: "Profile",
          choices: [{ value: "one", label: "Normal" }],
        },
      ],
    })
    .mockResolvedValueOnce({ offer: "", options: [] });
  const send = vi.fn().mockRejectedValue(
    new V2ProblemError("createRequest", {
      type: "https://siloserver.org/problems/validation_failed",
      title: "Invalid",
      instance: "/api/v2/requests",
      detail: "The settings changed.",
      status: 422,
      errors: [{ location: "body.options_offer", code: "expired", detail: "Expired" }],
    }),
  );
  const { result } = renderHook(() => useRequestOptionPrompt());
  await act(() => result.current.start({ title: "Movie", load, send }));
  expect(send).not.toHaveBeenCalled();
  await act(() =>
    result.current.prompt!.submit({ options_offer: "old", options: { profile: "one" } }),
  );
  expect(result.current.prompt?.stale).toBe(true);
  expect(result.current.prompt?.offer?.options).toHaveLength(0);
  expect(send).toHaveBeenCalledTimes(1);
});

it("never saves an empty offer when a pending request has no editable settings", async () => {
  const send = vi.fn();
  const { result } = renderHook(() => useRequestOptionPrompt());
  await act(() =>
    result.current.start({
      title: "Movie",
      edit: true,
      load: async () => ({ offer: "", options: [] }),
      send,
    }),
  );
  expect(send).not.toHaveBeenCalled();
  expect(result.current.prompt).toBeNull();
});

it("allows retry after a transient failure approving a default-only offer", async () => {
  const load = async () => ({ offer: "defaults", options: [] });
  const send = vi.fn().mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce({});
  const { result } = renderHook(() => useRequestOptionPrompt());
  await act(() => result.current.start({ title: "Movie", load, send }));
  await act(() => result.current.start({ title: "Movie", load, send }));
  expect(send).toHaveBeenCalledTimes(2);
  expect(send).toHaveBeenLastCalledWith({ options_offer: "defaults", options: {} });
});

it("never reuses an exact selection when a season scope changes even with matching offers", () => {
  const versions = [
    { version: "uhd" as const, offer: "token", requires_approval: true, options: [] },
  ];
  const { result, rerender } = renderHook((offer) => useRequestPicks(offer, false, true), {
    initialProps: { offer: "auto", options: [], versions },
  });
  act(() => result.current.fields.onVersion("uhd"));
  expect(result.current.chosen?.intent?.selection).toBe("uhd");
  rerender({ offer: "other", options: [], versions });
  expect(result.current.chosen).toBeNull();
});

it("stops an automatic request if only explicit versions remain available", async () => {
  const send = vi.fn();
  const load = async () => ({
    offer: "",
    options: [],
    automatic_unavailable: true,
    versions: [
      { version: "standard" as const, offer: "standard", requires_approval: true, options: [] },
    ],
  });
  const { result } = renderHook(() => useRequestOptionPrompt());
  await act(() => result.current.start({ title: "Movie", load, send }));
  expect(send).not.toHaveBeenCalled();
  expect(result.current.prompt?.chooseVersion).toBe(true);
});

it("carries only the version into a fresh season offer and stops if that version expires", () => {
  const versions = [
    { version: "uhd" as const, offer: "season-one", requires_approval: true, options: [] },
  ];
  const initialProps = { offer: { offer: "auto", versions, options: [] }, stale: false };
  const { result, rerender } = renderHook(
    ({ offer, stale }) => useRequestPicks(offer, stale, true, "uhd"),
    { initialProps },
  );
  expect(result.current.chosen?.intent).toEqual({
    version: 1,
    selection: "uhd",
    offer: "season-one",
  });
  rerender({
    offer: { ...initialProps.offer, versions: [{ ...versions[0]!, offer: "season-two" }] },
    stale: false,
  });
  expect(result.current.chosen?.intent?.offer).toBe("season-two");
  rerender({ offer: { ...initialProps.offer, versions: [] }, stale: false });
  expect(result.current.chosen).toBeNull();
  rerender({ ...initialProps, stale: true });
  expect(result.current.chosen).toBeNull();
});
