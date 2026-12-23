// @vitest-environment node

import { describe, expect, it } from "vitest";
import type { StreamNode } from "@/api/types";
import {
  HW_ACCEL_INHERIT,
  describeNodeDrain,
  hwDeviceSyntaxChanges,
  nodeUsesCUDADevices,
} from "./adminNodesPresentation";

function makeNode(overrides: Partial<StreamNode> = {}): StreamNode {
  return {
    id: 1,
    name: "transcode-1",
    type: "transcode",
    url: "http://10.0.0.5:8082",
    enabled: true,
    healthy: true,
    active_jobs: 0,
    group: null,
    max_jobs: null,
    max_bandwidth_kbps: null,
    egress_kbps: 0,
    last_health_check: "2026-08-26T11:59:50Z",
    created_at: "2026-08-01T00:00:00Z",
    ...overrides,
  };
}

describe("nodeUsesCUDADevices", () => {
  // Auto is not inheritance: it tells this node to detect against its own
  // hardware, so what the cluster names says nothing about what it will run.
  // Reading the cluster there would switch a node whose Auto resolves QSV to
  // CUDA syntax and throw away a valid render-path override.
  it("keeps an explicit auto on the node's own resolution", () => {
    const qsv = makeNode({ capabilities: { resolved: "qsv" } });
    expect(nodeUsesCUDADevices(qsv, "auto", "nvenc")).toBe(false);
    const nvenc = makeNode({ capabilities: { resolved: "nvenc" } });
    expect(nodeUsesCUDADevices(nvenc, "auto", "qsv")).toBe(true);
  });
});

describe("hwDeviceSyntaxChanges", () => {
  // Under an NVENC cluster, giving up a QSV override means the device value has
  // to be a CUDA identity — the render path it holds cannot become one.
  it("reports a crossing when inheritance flips the syntax", () => {
    const node = makeNode({
      capabilities: { resolved: "qsv" },
      hw_accel_override: "qsv",
      hw_device_override: "/dev/dri/renderD128",
    });
    expect(hwDeviceSyntaxChanges(node, "qsv", HW_ACCEL_INHERIT, "nvenc")).toBe(true);
    expect(hwDeviceSyntaxChanges(node, HW_ACCEL_INHERIT, "qsv", "nvenc")).toBe(true);
  });
});

describe("describeNodeDrain", () => {
  it("says safe to stop only once the node reports it is drained", () => {
    expect(
      describeNodeDrain(makeNode({ drain_requested: true, drain_state: "drained" })),
    ).toMatchObject({ phase: "drained", label: "Drained · safe to stop" });
  });

  it("does not claim a drained state for a node that stopped answering", () => {
    expect(
      describeNodeDrain(
        makeNode({ healthy: false, drain_requested: true, drain_state: "drained" }),
      ),
    ).toMatchObject({ phase: "draining", label: "Draining · not answering" });
    expect(describeNodeDrain(makeNode({ healthy: false, drain_state: "none" }))).toBeNull();
  });
});
