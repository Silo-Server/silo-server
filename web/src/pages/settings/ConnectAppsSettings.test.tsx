import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { expect, it, vi } from "vitest";

import ConnectAppsSettings from "./ConnectAppsSettings";

const info = vi.hoisted(() => ({ public_url: "" }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: { username: "test" }, profile: null }),
}));
vi.mock("@/hooks/queries/account", () => ({ useAccountIdentities: () => ({}) }));
vi.mock("@/hooks/queries/authProviders", () => ({ useAuthProviders: () => ({}) }));
vi.mock("@/hooks/queries/profiles", () => ({ useProfiles: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/serverConnections", () => ({ usePublicServerURL: () => ({}) }));
vi.mock("@/hooks/queries/compat", () => ({
  useCompatConnectInfo: () => ({
    data: { jellyfin: { enabled: true, pending_restart: false, ...info } },
  }),
}));

it.each(["https://media.example.org:80960", "http://192.168.1.20:0", "http://*:8096"])(
  "never offers %s, which can never work",
  async (address) => {
    info.public_url = address;
    render(<ConnectAppsSettings />, { wrapper: MemoryRouter });
    const jellyfin = screen.queryByRole("tab", { name: /Jellyfin/ });
    await userEvent.click(jellyfin ?? screen.getAllByRole("button", { name: /Jellyfin/ })[0]!);
    expect(screen.getByText(/No public address configured/)).toBeInTheDocument();
    expect(document.body).not.toHaveTextContent(address);
  },
);
