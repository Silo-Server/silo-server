// @vitest-environment jsdom
import type { ReactNode } from "react";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { DirectConnectionsHostStatus } from "@/hooks/queries/admin/directConnections";
import { AppIntlProvider, createAppIntl } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
// CI's web tests check out only the English and pseudo-English catalogs.
import pseudo from "@/locales/en-XA.json";

import { DirectConnectionsSection } from "./DirectConnectionsSection";

type Knob = DirectConnectionsHostStatus["knobs"][number];
type Feature = DirectConnectionsHostStatus["features"][number];
type Listener = NonNullable<DirectConnectionsHostStatus["listeners"]>[number];

const state = vi.hoisted(() => ({
  host: undefined as unknown,
  persistedEnabled: "true",
  dirtyCount: 0,
  dirtyKeys: [] as string[],
  loaded: true,
  loadError: false,
  retryLoad: vi.fn(),
  peerTotal: 3,
  engineRunning: true,
}));

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => ({
    getValue: () => "",
    getPersistedValue: (key: string) =>
      key === "direct_connections.enabled" ? state.persistedEnabled : "",
    setValue: vi.fn(),
    isDirty: (key: string) => state.dirtyKeys.includes(key),
    dirtyCount: state.dirtyCount,
    save: vi.fn(),
    discard: vi.fn(),
    isSaving: false,
    loaded: state.loaded,
    isPending: !state.loaded && !state.loadError,
    loadError: state.loadError,
    retryLoad: state.retryLoad,
    envVar: () => undefined,
  }),
}));
vi.mock("@/hooks/queries/admin/directConnections", () => ({
  useAdminDirectConnectionsStatus: () => ({
    isLoading: false,
    isError: false,
    error: null,
    data: { enabled: true, hosts: [state.host] },
  }),
  useRefreshDirectConnections: () => ({ isPending: false, isError: false, mutate: vi.fn() }),
  PEERS_PAGE_SIZE: 50,
  useAdminDirectConnectionPeers: () => ({
    isLoading: false,
    isError: false,
    isFetchNextPageError: false,
    data: {
      pages: [
        {
          items: [],
          page: { has_more: false },
          total: state.peerTotal,
          engine_running: state.engineRunning,
        },
      ],
      pageParams: [undefined],
    },
  }),
  useDirectConnectionPeerList: () => ({
    rows: [],
    total: state.peerTotal,
    liveTotal: state.peerTotal,
    hasMore: false,
    isLoading: false,
    error: null,
    loadMore: vi.fn(),
    retry: vi.fn(),
    isRetrying: false,
    isLoadingMore: false,
    loadMoreError: null,
  }),
}));

function show(
  overrides: Partial<DirectConnectionsHostStatus>,
  wrapper?: ({ children }: { children: ReactNode }) => ReactNode,
) {
  state.host = {
    host: { id: "api", name: "API", role: "api" },
    checked_at: "2026-11-01T10:00:00.000Z",
    features: [],
    knobs: [],
    ...overrides,
  } satisfies DirectConnectionsHostStatus;
  render(<DirectConnectionsSection />, wrapper ? { wrapper } : undefined);
}

/** The row (term, value, and notes) that holds a label; a summary tile with the same text is not one. */
function row(label: string) {
  const term = screen.getAllByText(label).find((element) => element.closest("dt"));
  const container = term?.closest("div.grid");
  if (!(container instanceof HTMLElement)) throw new Error(`no row for ${label}`);
  return within(container);
}

/** Opens the fold that holds the host tuning rows and the listeners. */
function openTuning() {
  fireEvent.click(screen.getByRole("button", { name: /^Host tuning and listeners/ }));
}

const congestion: Knob = {
  env: "SILO_NET_TCP_CONGESTION",
  default: "bbr",
  effective: "bbr",
  allowed: ["bbr", "off"],
};
const sendBuffer: Knob = {
  env: "SILO_NET_TCP_SEND_BUFFER",
  default: "33554432",
  effective: "33554432",
};

function listener(sendBufferRow: Listener["send_buffer"]): Listener {
  return {
    listener: "api",
    requested: "bbr",
    granted: "bbr",
    state: "on",
    reason: "",
    send_buffer: sendBufferRow,
  };
}

function netAdmin(overrides: Partial<Feature>): Feature {
  return { feature: "cap_net_admin", kind: "local", state: "off", ...overrides };
}

afterEach(() => {
  cleanup();
  // The fold and Advanced remember whether they were open.
  localStorage.clear();
  state.peerTotal = 3;
  state.engineRunning = true;
  state.persistedEnabled = "true";
  state.dirtyCount = 0;
  state.dirtyKeys = [];
  state.loaded = true;
  state.loadError = false;
  state.retryLoad.mockClear();
});

describe("host tuning values", () => {
  it("shows algorithm names in capitals and byte sizes formatted", () => {
    show({ knobs: [congestion, sendBuffer] });
    expect(screen.queryByText("TCP congestion control")).not.toBeInTheDocument();
    openTuning();

    const algorithm = row("TCP congestion control");
    expect(algorithm.getByText("Active: BBR")).toBeInTheDocument();
    expect(algorithm.getByText("Default: BBR")).toBeInTheDocument();
    expect(algorithm.getByText("Allowed: BBR, Off")).toBeInTheDocument();

    const buffer = row("TCP send buffer");
    expect(buffer.getByText("Active: 32.0 MB")).toBeInTheDocument();
    expect(buffer.getByText("Default: 32.0 MB")).toBeInTheDocument();
    expect(screen.queryByText(/33554432/)).not.toBeInTheDocument();
  });

  it("shows off as the Off state and keeps an unparsed request as sent", () => {
    show({
      knobs: [
        { ...congestion, effective: "off", requested: "bbrr", reason: "invalid" },
        { ...sendBuffer, effective: "off", requested: "lots", reason: "invalid" },
      ],
    });
    openTuning();

    const algorithm = row("TCP congestion control");
    expect(algorithm.getByText("Active: Off")).toBeInTheDocument();
    expect(algorithm.getByText("Requested: bbrr")).toBeInTheDocument();
    const buffer = row("TCP send buffer");
    expect(buffer.getByText("Active: Off")).toBeInTheDocument();
    expect(buffer.getByText("Requested: lots")).toBeInTheDocument();
  });
});

describe("states that need no action", () => {
  it("shows a send buffer that needs no increase as Not needed, without a reason line", () => {
    show({
      listeners: [listener({ state: "off", reason: "not_needed", requested: 0, granted: 0 })],
    });
    openTuning();

    expect(screen.getByText("Send buffer: Not needed")).toBeInTheDocument();
    expect(screen.queryByText("No increase needed")).not.toBeInTheDocument();
    expect(screen.queryByText("Send buffer: Off")).not.toBeInTheDocument();
  });

  it("shows a dropped NET_ADMIN capability as Not needed when no buffer needed it", () => {
    show({
      features: [
        netAdmin({ reason: "net_admin_dropped" }),
        {
          feature: "socket_send_buffer",
          kind: "local",
          state: "on",
          requested: "33554432",
          granted: "33554432",
        },
      ],
    });

    const capability = row("NET_ADMIN capability");
    expect(capability.getByText("Not needed")).toBeInTheDocument();
    expect(screen.queryByText("NET_ADMIN capability dropped")).not.toBeInTheDocument();
    expect(screen.queryByText("NET_ADMIN capability missing")).not.toBeInTheDocument();
  });

  it("keeps a missing NET_ADMIN capability Off when a buffer needed it, and says why on the buffer", () => {
    show({
      features: [
        netAdmin({ reason: "no_cap_net_admin" }),
        {
          feature: "socket_send_buffer",
          kind: "local",
          state: "capped",
          reason: "no_cap_net_admin",
          requested: "33554432",
          granted: "212992",
        },
      ],
    });

    const capability = row("NET_ADMIN capability");
    expect(capability.getByText("Off")).toBeInTheDocument();
    expect(capability.queryByText("NET_ADMIN capability missing")).not.toBeInTheDocument();
    // The reason stays on the buffer row, which is what it affects.
    expect(row("Socket send buffer").getByText("NET_ADMIN capability missing")).toBeInTheDocument();
  });

  it("keeps a missing NET_ADMIN capability Off when only a listener send buffer needed it", () => {
    show({
      features: [
        netAdmin({ reason: "no_cap_net_admin" }),
        { feature: "socket_send_buffer", kind: "local", state: "on" },
      ],
      listeners: [
        listener({
          state: "capped",
          reason: "no_net_admin",
          requested: 33554432,
          granted: 212992,
        }),
      ],
    });
    openTuning();

    const capability = row("NET_ADMIN capability");
    expect(capability.getByText("Off")).toBeInTheDocument();
    expect(capability.queryByText("Not needed")).not.toBeInTheDocument();
    expect(capability.queryByText("NET_ADMIN capability missing")).not.toBeInTheDocument();
    // The reason shows once, on the listener's send buffer.
    expect(screen.getAllByText("NET_ADMIN capability missing")).toHaveLength(1);
  });
});

describe("direct connection tuning rows", () => {
  const udpPort: Knob = {
    env: "SILO_NET_DIRECT_UDP_PORT",
    default: "8094",
    effective: "8094",
    min: "1",
    max: "65535",
  };
  const gso: Knob = {
    env: "SILO_NET_DIRECT_GSO",
    default: "on",
    effective: "on",
    allowed: ["on", "off"],
  };
  const bbrLoss: Knob = {
    env: "SILO_NET_DIRECT_BBR_LOSS",
    default: "both",
    effective: "off",
    requested: "none",
    reason: "invalid",
    allowed: ["both", "no_lower", "loss_thresh", "off"],
  };
  const receiveWindow: Knob = {
    env: "SILO_NET_DIRECT_RECEIVE_WINDOW",
    default: "128",
    effective: "64",
    min: "4",
    max: "128",
  };
  const ackDecimation: Knob = {
    env: "SILO_NET_DIRECT_ACK_DECIMATION",
    default: "on",
    effective: "off",
    allowed: ["on", "off"],
  };

  it("names each direct variable and shows on and off as states", () => {
    show({ knobs: [udpPort, gso, bbrLoss, receiveWindow, ackDecimation] });
    openTuning();

    expect(row("Direct connection UDP port").getByText("Active: 8094")).toBeInTheDocument();
    const offload = row("UDP segmentation offload");
    expect(offload.getByText("Active: On")).toBeInTheDocument();
    expect(offload.getByText("Default: On")).toBeInTheDocument();
    expect(offload.getByText("Allowed: On, Off")).toBeInTheDocument();
    const decimation = row("ACK decimation");
    expect(decimation.getByText("Active: Off")).toBeInTheDocument();
    expect(decimation.getByText("Default: On")).toBeInTheDocument();
    const loss = row("BBR loss policy");
    expect(loss.getByText("Active: Off")).toBeInTheDocument();
    expect(loss.getByText("Requested: none")).toBeInTheDocument();
  });

  it("shows the receive window with its unit", () => {
    show({ knobs: [receiveWindow] });
    openTuning();

    const window = row("Client receive window");
    expect(window.getByText("Active: 64.0 MB")).toBeInTheDocument();
    expect(window.getByText("Default: 128.0 MB")).toBeInTheDocument();
    expect(screen.queryByText(/Active: 64$/)).not.toBeInTheDocument();
  });

  it("shows the allowed range under each numeric row, formatted like its value", () => {
    show({
      knobs: [udpPort, receiveWindow, { ...sendBuffer, min: "1", max: "1073741823" }, gso],
    });
    openTuning();

    expect(row("Direct connection UDP port").getByText("Range: 1 to 65535")).toBeInTheDocument();
    expect(row("Client receive window").getByText("Range: 4.0 MB to 128.0 MB")).toBeInTheDocument();
    expect(row("TCP send buffer").getByText("Range: 1 B to 1024.0 MB")).toBeInTheDocument();
    expect(row("UDP segmentation offload").queryByText(/Range:/)).not.toBeInTheDocument();
  });

  it("says a malformed receive window kept its default", () => {
    show({
      knobs: [{ ...receiveWindow, effective: "128", requested: "x", reason: "invalid_default" }],
    });
    openTuning();

    const window = row("Client receive window");
    expect(window.getByText("Requested: x")).toBeInTheDocument();
    expect(window.getByText("Invalid value; using the default")).toBeInTheDocument();
  });

  it("says what Run check does", () => {
    show({});

    expect(
      screen.getByText(/^Run check asks the STUN servers for this server’s public address/),
    ).toBeInTheDocument();
    expect(screen.queryByText(/Turning this on opens a UDP port/)).not.toBeInTheDocument();
    expect(screen.queryByText(/do not start direct playback/)).not.toBeInTheDocument();
  });

  it("leaves no plain English in the new lines under the pseudo-locale", () => {
    const intl = createAppIntl("en-XA", pseudo);
    const observedAt = "2026-11-01T09:00:00.000Z";
    show(
      {
        features: [
          { feature: "reachability", kind: "network", state: "on", observed_at: observedAt },
          { feature: "nat_mapping", kind: "network", state: "on", detail: "203.0.113.7:43872" },
          { feature: "engine", kind: "local", state: "on" },
        ],
        knobs: [{ ...receiveWindow, effective: "128", requested: "x", reason: "invalid_default" }],
      },
      ({ children }) => <AppIntlProvider intl={intl}>{children}</AppIntlProvider>,
    );
    // The fold's button is the first one that can expand; its title is pseudo text here.
    fireEvent.click(screen.getAllByRole("button", { expanded: false })[0]!);

    expect(screen.getByText(/^⟦Ŕåñĝé: /)).toBeInTheDocument();
    expect(screen.getByText(/^⟦Îñṽåļîđ ṽåļûé; ûšîñĝ ţĥé đéƒåûļţ/)).toBeInTheDocument();
    expect(screen.getByText(/^⟦Ŕûñ çĥéçķ åšķš /)).toBeInTheDocument();
    // The pseudo form pads the message with tildes. The time is the one formatDateTime gives here,
    // with the whitespace collapsed the way Testing Library collapses the text it matches.
    const observedTime = formatDateTime(observedAt, { seconds: false })
      .replace(/\s+/g, " ")
      .replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    expect(
      screen.getByText(new RegExp(`^⟦Ļåšţ đîŕéçţ çöññéçţîöñ ƒŕöɱ öûţšîđé: ${observedTime}~+⟧$`)),
    ).toBeInTheDocument();
    expect(
      screen.queryByText(/Range:|Invalid value|Run check asks|Last direct connection from outside/),
    ).not.toBeInTheDocument();
    // Every block heading (the addresses, both feature groups, the connected devices) is pseudo
    // text, and so is the count line and the probe row's public IP.
    const headings = screen.getAllByRole("heading", { level: 4 });
    expect(headings.length).toBeGreaterThanOrEqual(5);
    expect(headings.every((heading) => heading.textContent?.startsWith("⟦"))).toBe(true);
    expect(screen.queryByText(/devices? connected directly|Public IP:/)).not.toBeInTheDocument();
  });
});

describe("summary and addresses", () => {
  const port: Knob = {
    env: "SILO_NET_DIRECT_UDP_PORT",
    default: "8094",
    effective: "8094",
    min: "1",
    max: "65535",
  };

  it("shows the port while the feature is off, with no count, devices or open Advanced", () => {
    state.persistedEnabled = "false";
    show({ knobs: [port] });

    expect(screen.getByText("Direct connection UDP port")).toBeInTheDocument();
    expect(screen.getByText("8094")).toBeInTheDocument();
    expect(screen.queryByText(/connected directly/)).not.toBeInTheDocument();
    expect(screen.queryByText("Connected devices")).not.toBeInTheDocument();
    const advanced = screen.getByRole("button", { name: /^Advanced/ });
    expect(advanced).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByText("STUN servers")).not.toBeInTheDocument();
  });

  it("groups the addresses by source and counts the connected devices", () => {
    show({
      knobs: [port],
      endpoint_candidates: {
        items: [
          { endpoint: "198.51.100.20:8094", source: "announced" },
          { endpoint: "203.0.113.7:43872", source: "port_mapping" },
          { endpoint: "203.0.113.7:61234", source: "stun" },
          { endpoint: "203.0.113.7:8094", source: "stun_local_port" },
          { endpoint: "192.168.1.20:8094", source: "local" },
          { endpoint: "172.17.0.1:8094", source: "unknown" },
        ],
      },
    });

    // An address group is a heading and its list in one block.
    const group = (name: string) => within(screen.getByRole("heading", { name }).parentElement!);
    const announced = group("Your announced endpoints");
    expect(announced.getByText("198.51.100.20:8094")).toBeInTheDocument();
    expect(announced.getByText("Your entry")).toBeInTheDocument();
    const derived = group("Derived from UDP port 8094");
    expect(derived.getByText("203.0.113.7:43872")).toBeInTheDocument();
    expect(derived.getByText("Router port mapping")).toBeInTheDocument();
    expect(derived.getByText("Public address via STUN")).toBeInTheDocument();
    expect(derived.getByText("Guessed from STUN and the port")).toBeInTheDocument();
    const detected = group("Detected on this server");
    expect(detected.getByText("192.168.1.20:8094")).toBeInTheDocument();
    expect(detected.getByText("Host address")).toBeInTheDocument();
    expect(detected.getByText("172.17.0.1:8094")).toBeInTheDocument();
    expect(detected.getByText("Unknown")).toBeInTheDocument();
    expect(screen.getByText("3 devices connected directly")).toBeInTheDocument();
  });

  it("shows no device count when the replica that answered does not run the engine", () => {
    state.peerTotal = 0;
    state.engineRunning = false;
    show({ knobs: [port] });

    expect(screen.queryByText(/devices? connected directly/)).not.toBeInTheDocument();
  });

  it("says the address list is not available when the status carries none", () => {
    show({ knobs: [port] });

    const heading = screen.getByRole("heading", { name: "Addresses this server offers devices" });
    // The block holds the heading's wrapper and the line that follows it.
    const block = within(heading.parentElement!.parentElement!);
    expect(block.getByText("Not available")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Your announced endpoints" })).toBeNull();
  });

  it("shows the probe rows' public IP without the port", () => {
    show({
      features: [
        { feature: "nat_mapping", kind: "network", state: "on", detail: "203.0.113.7:43872" },
        { feature: "ipv4", kind: "network", state: "on", detail: "203.0.113.7:43872" },
        { feature: "ipv6", kind: "network", state: "on", detail: "[2001:db8::1]:43872" },
      ],
    });

    expect(screen.getAllByText("Public IP: 203.0.113.7")).toHaveLength(2);
    expect(screen.getByText("Public IP: 2001:db8::1")).toBeInTheDocument();
    expect(screen.queryByText(/43872/)).not.toBeInTheDocument();
  });
});

describe("host tuning field names", () => {
  it("shows a variable with no label by its name alone", () => {
    show({ knobs: [{ env: "SILO_NET_FUTURE_KNOB", default: "a", effective: "a" }] });
    openTuning();

    const variable = screen.getByText("SILO_NET_FUTURE_KNOB");
    expect(variable.closest("dt")).toHaveTextContent(/^SILO_NET_FUTURE_KNOB$/);
  });
});

describe("section visibility", () => {
  it("hides readiness once enablement is off and nothing is staged", () => {
    state.persistedEnabled = "false";
    show({});

    expect(screen.queryByRole("heading", { name: "API server" })).not.toBeInTheDocument();
    expect(screen.queryByText(/^API server/)).not.toBeInTheDocument();
  });

  it("keeps a staged draft reachable after another administrator turns the feature off", () => {
    state.persistedEnabled = "false";
    state.dirtyCount = 1;
    show({});

    expect(screen.getByText("Enable direct connections")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Discard" })).toBeInTheDocument();
  });

  it("shows the toggle without readiness or connected devices while enablement is off", () => {
    state.persistedEnabled = "false";
    show({});

    expect(screen.getByText("Enable direct connections")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "API server" })).not.toBeInTheDocument();
    expect(screen.queryByText(/^API server/)).not.toBeInTheDocument();
    expect(screen.queryByText("Connected devices")).not.toBeInTheDocument();
  });

  it.each([
    { key: "direct_connections.port_mapping", label: "Port mapping" },
    { key: "direct_connections.announced_endpoints", label: "Announced endpoints" },
  ])(
    "keeps Advanced and the save bar while $label is staged after enablement turns off",
    ({ key, label }) => {
      state.persistedEnabled = "false";
      state.dirtyCount = 1;
      state.dirtyKeys = [key];
      show({});

      expect(screen.getByText(label)).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Discard" })).toBeInTheDocument();
    },
  );
});

describe("settings that have not loaded", () => {
  it("keeps the toggle off-limits until the settings arrive", () => {
    state.persistedEnabled = "false";
    state.loaded = false;
    show({});

    expect(screen.getByRole("switch")).toBeDisabled();
  });

  it("keeps the toggle off-limits after a failed load and offers a retry", () => {
    state.persistedEnabled = "false";
    state.loaded = false;
    state.loadError = true;
    show({});

    expect(screen.getByRole("switch")).toBeDisabled();
    expect(screen.getByRole("alert")).toBeInTheDocument();
    fireEvent.click(within(screen.getByRole("alert")).getByRole("button"));
    expect(state.retryLoad).toHaveBeenCalledTimes(1);
  });

  it("lets an administrator edit the toggle once the settings have loaded", () => {
    state.persistedEnabled = "false";
    show({});

    expect(screen.getByRole("switch")).toBeEnabled();
  });
});
