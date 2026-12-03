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
    data: { enabled: true, hosts: [state.host] },
  }),
  useRefreshDirectConnections: () => ({ isPending: false, isError: false, mutate: vi.fn() }),
  useAdminDirectConnectionPeers: () => ({ isLoading: false, isError: false, data: { items: [] } }),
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

/** The row (term, value, and notes) that holds a label. */
function row(label: string) {
  const container = screen.getByText(label).closest("div.grid");
  if (!(container instanceof HTMLElement)) throw new Error(`no row for ${label}`);
  return within(container);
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

    const window = row("Client receive window");
    expect(window.getByText("Active: 64.0 MB")).toBeInTheDocument();
    expect(window.getByText("Default: 128.0 MB")).toBeInTheDocument();
    expect(screen.queryByText(/Active: 64$/)).not.toBeInTheDocument();
  });

  it("shows the allowed range under each numeric row, formatted like its value", () => {
    show({
      knobs: [udpPort, receiveWindow, { ...sendBuffer, min: "1", max: "1073741823" }, gso],
    });

    expect(row("Direct connection UDP port").getByText("Range: 1 to 65535")).toBeInTheDocument();
    expect(row("Client receive window").getByText("Range: 4.0 MB to 128.0 MB")).toBeInTheDocument();
    expect(row("TCP send buffer").getByText("Range: 1 B to 1024.0 MB")).toBeInTheDocument();
    expect(row("UDP segmentation offload").queryByText(/Range:/)).not.toBeInTheDocument();
  });

  it("says a malformed receive window kept its default", () => {
    show({
      knobs: [{ ...receiveWindow, effective: "128", requested: "x", reason: "invalid_default" }],
    });

    const window = row("Client receive window");
    expect(window.getByText("Requested: x")).toBeInTheDocument();
    expect(window.getByText("Invalid value; using the default")).toBeInTheDocument();
  });

  it("says turning the setting on starts the engine", () => {
    show({});

    expect(
      screen.getByText(/^Turning this on opens a UDP port for direct connections/),
    ).toBeInTheDocument();
    expect(screen.queryByText(/do not start direct playback/)).not.toBeInTheDocument();
  });

  it("leaves no plain English in the new lines under the pseudo-locale", () => {
    const intl = createAppIntl("en-XA", pseudo);
    const observedAt = "2026-11-01T09:00:00.000Z";
    show(
      {
        features: [
          { feature: "reachability", kind: "network", state: "on", observed_at: observedAt },
        ],
        knobs: [{ ...receiveWindow, effective: "128", requested: "x", reason: "invalid_default" }],
      },
      ({ children }) => <AppIntlProvider intl={intl}>{children}</AppIntlProvider>,
    );

    expect(screen.getByText(/^⟦Ŕåñĝé: /)).toBeInTheDocument();
    expect(screen.getByText(/^⟦Îñṽåļîđ ṽåļûé; ûšîñĝ ţĥé đéƒåûļţ/)).toBeInTheDocument();
    expect(screen.getByText(/^⟦Ţûŕñîñĝ ţĥîš öñ öþéñš/)).toBeInTheDocument();
    // The pseudo form pads the message with tildes. The time is the one formatDateTime gives here,
    // with the whitespace collapsed the way Testing Library collapses the text it matches.
    const observedTime = formatDateTime(observedAt, { seconds: false })
      .replace(/\s+/g, " ")
      .replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    expect(
      screen.getByText(new RegExp(`^⟦Ļåšţ đîŕéçţ çöññéçţîöñ ƒŕöɱ öûţšîđé: ${observedTime}~+⟧$`)),
    ).toBeInTheDocument();
    expect(
      screen.queryByText(
        /Range:|Invalid value|Turning this on opens|Last direct connection from outside/,
      ),
    ).not.toBeInTheDocument();
  });
});

describe("host tuning field names", () => {
  it("shows a variable with no label by its name alone", () => {
    show({ knobs: [{ env: "SILO_NET_FUTURE_KNOB", default: "a", effective: "a" }] });

    const variable = screen.getByText("SILO_NET_FUTURE_KNOB");
    expect(variable.closest("dt")).toHaveTextContent(/^SILO_NET_FUTURE_KNOB$/);
  });
});

describe("section visibility", () => {
  it("hides readiness once enablement is off and nothing is staged", () => {
    state.persistedEnabled = "false";
    show({});

    expect(screen.queryByRole("heading", { name: "API server" })).not.toBeInTheDocument();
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
