import { useQuery } from "@tanstack/react-query";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import type { NodeDetectedBackend } from "@/api/types";
import { adminKeys } from "../keys";

/**
 * How often the API host's own sample is re-read. The sampler publishes every
 * few seconds and the read costs nothing (it returns an already-published
 * snapshot), so this is set by how live an operator expects a resource panel to
 * feel, not by what the server can afford.
 */
const SYSTEM_RESOURCES_REFRESH_MS = 15_000;

interface BuildInfo {
  display: string;
  revision: string;
  dirty: boolean;
  vcs_time: string;
  build_number?: number;
  built_at?: string;
  available: boolean;
}

export interface RenderDeviceInfo {
  path: string;
  /** The card's PCI slot, which `host_gpus` names it by too. */
  pci_address?: string;
  description: string;
}

export interface HostGPU {
  /** "intel", "nvidia" or "amd". */
  vendor: string;
  pci_address: string;
  /**
   * "available" when Silo can open the device, which doesn't mean it works.
   * Otherwise what is in the way: "not_shared" (the container wasn't given
   * the device), "no_permission" or "no_driver".
   */
  access: string;
}

export interface NodeHWAccel {
  node_url: string;
  node_name?: string;
  resolved?: string;
  render_devices?: string[];
  render_device_details?: RenderDeviceInfo[];
  error?: string;
}

export interface ToneMapCapability {
  mode: string;
  backend: string;
  filter: string;
  source_kinds: string[];
}

export interface HWAccelInfo {
  resolved: string;
  render_devices: string[];
  render_device_details?: RenderDeviceInfo[];
  intel_detected: boolean;
  /**
   * Probe outcome per backend. `resolved` echoes an explicitly configured
   * backend even when it was never verified, so only a verified entry here
   * proves the hardware works.
   */
  detected_backends?: NodeDetectedBackend[];
  source: "local" | "transcode_node";
  node_url?: string;
  /** Validated tone-map executors on this server or its transcode nodes. */
  tone_map_capabilities?: ToneMapCapability[];
  /** The machine's graphics cards, including any Silo can't use. Older nodes leave it out. */
  host_gpus?: HostGPU[];
  /** Per-node inventories when transcode nodes are registered. */
  nodes?: NodeHWAccel[];
  /** The saved settings this server ran the check with. Missing when it didn't, or a node answered. */
  checked_settings?: Record<string, string>;
  /** Set here, not by the server: answers in a row that did not name the asked-for settings. */
  unmatched?: number;
}

export function useBuildInfo() {
  return useQuery({
    queryKey: adminKeys.buildInfo(),
    queryFn: async (): Promise<BuildInfo> => {
      const info = await v2("GET /api/v2/admin/system/build");
      return { ...info, vcs_time: info.vcs_time ?? "" };
    },
    staleTime: Number.POSITIVE_INFINITY,
    retry: false,
  });
}

/**
 * The API host's own resource sample. `retry: false` because a server predating
 * the endpoint 404s and there is nothing to retry into — the caller renders the
 * same "not being sampled" state it uses for a non-Linux host.
 */
export function useSystemResources(enabled = true) {
  const capabilities = useQuery({
    queryKey: [...adminKeys.systemResources(), "capabilities"],
    queryFn: () => v2("GET /api/v2/admin/system/resources/capabilities"),
    staleTime: 60_000,
    retry: false,
    enabled,
  });
  return useQuery({
    queryKey: adminKeys.systemResources(),
    queryFn: () => v2("GET /api/v2/admin/system/resources"),
    select: (data) =>
      capabilities.data?.state === "available" && capabilities.data.instance_attribution
        ? data
        : { ...data, attribution: undefined },
    refetchInterval: SYSTEM_RESOURCES_REFRESH_MS,
    staleTime: SYSTEM_RESOURCES_REFRESH_MS,
    retry: false,
    enabled,
  });
}

/**
 * `refreshMs` says how soon to check again, given the latest answer and
 * whether a check after it failed.
 *
 * `checkedFor` holds the saved settings the answer should be about. A
 * change asks again, and the last answer stays as placeholder data meanwhile:
 * its device list is still useful, its verification is not.
 */
export function useHWAccelDetection(
  enabled = true,
  refreshMs?: (latest: HWAccelInfo, failed: boolean) => number | false,
  checkedFor: Readonly<Record<string, string>> = {},
) {
  const profileContext = captureProfileRequestContext();
  const authorityKey = [
    ...adminKeys.hwAccel(),
    profileContext?.serverOrigin,
    profileContext?.authContextVersion,
    profileContext?.profileId,
    profileContext?.profileTokenGeneration,
  ];
  return useQuery({
    queryKey: [...authorityKey, ...Object.values(checkedFor)],
    placeholderData: (previous: HWAccelInfo | undefined, query) =>
      authorityKey.every((part, index) => query?.queryKey[index] === part) ? previous : undefined,
    queryFn: async ({ client, queryKey }): Promise<HWAccelInfo> => {
      if (!profileContext || !isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      const result = await v2("GET /api/v2/admin/system/hw-accel", {
        profileContext,
        retryAuthentication: false,
      });
      if (!isCapturedProfileAuthorityActive(profileContext))
        throw new StaleApiRequestContextError();
      if (result.source !== "local" && result.source !== "transcode_node")
        throw new Error("Unrecognized hardware inventory source.");
      const matched = Object.entries(checkedFor).every(
        ([key, value]) => result.checked_settings?.[key] === value,
      );
      const before = client.getQueryData<HWAccelInfo>(queryKey)?.unmatched ?? 0;
      return { ...result, source: result.source, unmatched: matched ? 0 : before + 1 };
    },
    staleTime: 60_000,
    retry: false,
    refetchInterval: ({ state }) =>
      (state.data && refreshMs?.(state.data, state.status === "error")) ?? false,
    enabled: enabled && profileContext !== null,
  });
}
