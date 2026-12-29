// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { storage } from "@/utils/storage";

import { resetPlayerFakes, show } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

/** What the library player keeps, in the place it keeps it. */
const saved = () => ({
  volume: storage.get(storage.KEYS.VOLUME),
  muted: storage.get(storage.KEYS.MUTED),
});
function remember(volume: number, muted = false) {
  storage.set(storage.KEYS.VOLUME, String(volume));
  storage.set(storage.KEYS.MUTED, String(muted));
}
const video = () => document.querySelector("video")!;
const slider = () => screen.getByRole("slider", { name: "Volume" });
const level = () => Number(slider().getAttribute("aria-valuenow"));
/** A pointer that is a finger, or is not. */
function pointer(coarse: boolean) {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: coarse && query.includes("coarse"),
    media: query,
    addEventListener() {},
    removeEventListener() {},
  }));
}

beforeEach(() => {
  resetPlayerFakes();
  localStorage.clear();
  pointer(false);
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("the live player's volume", () => {
  it("starts at the level the library player left, with a slider beside the mute button that shows it", async () => {
    remember(0.4);
    show();
    await waitFor(() => expect(video().volume).toBeCloseTo(0.4));
    expect(video().muted).toBe(false);
    await waitFor(() => expect(level()).toBe(40));
    const mute = screen.getByRole("button", { name: "Mute" });
    expect(mute.parentElement).toContainElement(slider());
  });

  it("starts muted when the library player was left muted, and says so", async () => {
    remember(0.7, true);
    show();
    await waitFor(() => expect(video().muted).toBe(true));
    expect(await screen.findByRole("button", { name: "Unmute" })).toBeInTheDocument();
    expect(level()).toBe(0);
    // The level under the mute is kept for when the sound comes back.
    expect(video().volume).toBeCloseTo(0.7);
  });

  it("turns up and down by a twentieth with the up and down arrows, and keeps the new level for both players", async () => {
    remember(0.5);
    show();
    await waitFor(() => expect(video().volume).toBeCloseTo(0.5));
    fireEvent.keyDown(document.body, { key: "ArrowUp" });
    await waitFor(() => expect(level()).toBe(55));
    expect(Number(saved().volume)).toBeCloseTo(0.55);
    fireEvent.keyDown(document.body, { key: "ArrowDown" });
    fireEvent.keyDown(document.body, { key: "ArrowDown" });
    await waitFor(() => expect(level()).toBe(45));
    expect(Number(saved().volume)).toBeCloseTo(0.45);
  });

  it("stops at silence and at full", async () => {
    remember(0.98);
    show();
    await waitFor(() => expect(video().volume).toBeCloseTo(0.98));
    fireEvent.keyDown(document.body, { key: "ArrowUp" });
    expect(video().volume).toBe(1);
    video().volume = 0.02;
    fireEvent.keyDown(document.body, { key: "ArrowDown" });
    expect(video().volume).toBe(0);
  });

  it("leaves the arrows to a list or a field that has them", async () => {
    remember(0.5);
    show();
    await waitFor(() => expect(video().volume).toBeCloseTo(0.5));
    const list = document.createElement("div");
    list.setAttribute("role", "listbox");
    const option = document.createElement("div");
    option.setAttribute("role", "option");
    option.tabIndex = 0;
    list.append(option);
    document.body.append(list);
    fireEvent.keyDown(option, { key: "ArrowUp" });
    expect(video().volume).toBeCloseTo(0.5);
    list.remove();
  });

  it("moves one step, not two, when the arrow is pressed on the slider itself", async () => {
    remember(0.5);
    show();
    await waitFor(() => expect(level()).toBe(50));
    fireEvent.keyDown(slider(), { key: "ArrowRight" });
    await waitFor(() => expect(level()).toBe(55));
    fireEvent.keyDown(slider(), { key: "ArrowUp" });
    await waitFor(() => expect(level()).toBe(60));
    expect(video().volume).toBeCloseTo(0.6);
  });

  it("remembers a mute, and brings the sound back when the slider is moved", async () => {
    remember(0.5);
    show();
    await waitFor(() => expect(level()).toBe(50));
    fireEvent.click(screen.getByRole("button", { name: "Mute" }));
    await waitFor(() => expect(saved().muted).toBe("true"));
    expect(level()).toBe(0);
    fireEvent.keyDown(slider(), { key: "ArrowRight" });
    await waitFor(() => expect(video().muted).toBe(false));
    await waitFor(() => expect(saved().muted).toBe("false"));
    expect(level()).toBe(55);
  });

  it("turns with the wheel over the control, as the library player's does", async () => {
    remember(0.5);
    show();
    await waitFor(() => expect(level()).toBe(50));
    fireEvent.wheel(slider(), { deltaY: -100 });
    await waitFor(() => expect(level()).toBe(55));
  });

  it("on a touch screen keeps the mute button and no slider: the device's own buttons set the level", async () => {
    pointer(true);
    remember(0.5, true);
    show();
    await waitFor(() => expect(video().muted).toBe(true));
    expect(screen.queryByRole("slider", { name: "Volume" })).toBeNull();
    fireEvent.click(await screen.findByRole("button", { name: "Unmute" }));
    await waitFor(() => expect(saved().muted).toBe("false"));
  });
});
