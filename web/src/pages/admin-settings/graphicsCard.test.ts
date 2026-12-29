import { expect, it } from "vitest";

import type { HostGPU, HWAccelInfo } from "@/hooks/queries/admin/system";

import { readGraphicsCard } from "./playbackSettings.utils";

const gpu = (vendor: string, access: string, pci_address = "0000:01:00.0"): HostGPU => ({
  vendor,
  access,
  pci_address,
});

function detection(info: Partial<HWAccelInfo>): HWAccelInfo {
  return { resolved: "none", source: "local", render_devices: [], intel_detected: false, ...info };
}

it("names the working card's vendor, though the machine has another", () => {
  const info = detection({
    resolved: "vaapi",
    detected_backends: [{ backend: "vaapi", verified: true, device: "/dev/dri/renderD129" }],
    render_device_details: [
      { path: "/dev/dri/renderD129", description: "AMD", pci_address: "0000:0d:00.0" },
    ],
    host_gpus: [gpu("nvidia", "not_shared"), gpu("amd", "available", "0000:0d:00.0")],
  });
  expect(readGraphicsCard(info)).toEqual({ state: "ready", vendor: "AMD" });
});

it("explains a half-shared NVIDIA card instead of its failed test", () => {
  const info = detection({
    detected_backends: [{ backend: "nvenc", verified: false, reason: "no NVENC device" }],
    host_gpus: [gpu("nvidia", "not_shared")],
  });
  expect(readGraphicsCard(info)).toEqual({
    state: "blocked",
    vendor: "NVIDIA",
    access: "not_shared",
  });
});

it("reports a reachable card that fails before one Silo can't reach", () => {
  const info = detection({
    detected_backends: [{ backend: "qsv", verified: false, reason: "MFX session failed" }],
    host_gpus: [gpu("intel", "available"), gpu("nvidia", "no_driver")],
  });
  expect(readGraphicsCard(info)).toEqual({
    state: "failed",
    vendor: "Intel",
    reason: "MFX session failed",
  });
});

it("doesn't let a card out of reach hide another one's failure", () => {
  const info = detection({
    detected_backends: [{ backend: "qsv", verified: false, reason: "MFX session failed" }],
    host_gpus: [gpu("intel", "available"), gpu("intel", "not_shared", "0000:03:00.0")],
  });
  expect(readGraphicsCard(info)).toMatchObject({ state: "failed", vendor: "Intel" });
});

it("offers no fix for this machine when it isn't what decides", () => {
  const node = detection({ source: "transcode_node", host_gpus: [gpu("nvidia", "not_shared")] });
  expect(readGraphicsCard(node)).toEqual({ state: "decided" });
  const otherBackend = detection({
    resolved: "nvenc",
    detected_backends: [{ backend: "qsv", verified: true }],
    host_gpus: [gpu("intel", "available")],
  });
  expect(readGraphicsCard(otherBackend)).toEqual({ state: "decided" });
});

it("treats an access a newer server reports as a card out of reach", () => {
  const info = detection({ host_gpus: [gpu("amd", "something_new")] });
  expect(readGraphicsCard(info)).toMatchObject({ state: "blocked", vendor: "AMD" });
});
