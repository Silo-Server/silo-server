import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { createGuestInvite, endGuest, listGuests } from "@/api/v2/watchTogetherGuests";
import type { WatchTogetherGuest } from "@/api/v2/watchTogetherGuests";
import { V2ProblemError } from "@/api/v2/request";
import { copyTextToClipboard } from "@/lib/clipboard";
import type { WatchTogetherRoomSnapshot } from "@/lib/watchTogether";
import { GuestInvites } from "./GuestInvites";

vi.mock("@/api/v2/watchTogetherGuests", () => ({
  createGuestInvite: vi.fn(),
  endGuest: vi.fn(),
  listGuests: vi.fn(),
}));
vi.mock("@/lib/clipboard", () => ({ copyTextToClipboard: vi.fn() }));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const created = "2026-01-01T00:00:00Z";
const invite = (id: string, reusable = false): WatchTogetherGuest => ({
  id,
  state: "invited",
  reusable,
  connected: false,
  watching: false,
  created_at: created,
  expires_at: "2026-01-02T00:00:00Z",
});
const alex: WatchTogetherGuest = {
  id: "alex",
  state: "joined",
  reusable: false,
  display_name: "Alex",
  connected: true,
  watching: true,
  created_at: created,
  joined_at: created,
};
const LINK = `/party-guest#wpi_${"A".repeat(43)}`;
let guests: WatchTogetherGuest[];

const room = { room_id: "room", members: [] } as unknown as WatchTogetherRoomSnapshot;

function renderDialog() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const view = render(<GuestInvites room={room} open onOpenChange={() => {}} />, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>{children}</QueryClientProvider>
    ),
  });
  return { ...view, client };
}

const createLink = () => fireEvent.click(screen.getByRole("button", { name: "Create guest link" }));

beforeEach(() => {
  guests = [];
  vi.mocked(listGuests).mockImplementation(async () => ({ items: [...guests], limit: 2 }));
  vi.mocked(createGuestInvite).mockImplementation(async (_room, reusable) => {
    guests.push(invite("new", reusable));
    return { guest: invite("new", reusable), invite_path: LINK };
  });
  vi.mocked(endGuest).mockImplementation(async (_room, id) => {
    guests = guests.filter((guest) => guest.id !== id);
  });
  vi.mocked(copyTextToClipboard).mockResolvedValue();
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

it("copies a new link, shows it with its QR code, and drops both when it is cancelled", async () => {
  renderDialog();
  createLink();
  expect(await screen.findByText(/^Guest link copied/)).toBeInTheDocument();
  const url = `${window.location.origin}${LINK}`;
  expect(copyTextToClipboard).toHaveBeenCalledWith(url);
  expect(screen.getByLabelText("Guest link")).toHaveValue(url);
  expect(screen.getByRole("img", { name: "QR code for the guest link" })).toBeInTheDocument();
  fireEvent.click(await screen.findByRole("button", { name: "Cancel link" }));
  await waitFor(() => expect(screen.queryByLabelText("Guest link")).toBeNull());
  expect(endGuest).toHaveBeenCalledWith("room", "new");
});

it("asks for a manual copy when the browser refuses the clipboard", async () => {
  vi.mocked(copyTextToClipboard).mockRejectedValue(new Error("denied"));
  renderDialog();
  createLink();
  expect(await screen.findByText(/^Copy this link now/)).toBeInTheDocument();
  expect(screen.queryByText(/^Guest link copied/)).toBeNull();
});

it("shows why a link was refused and clears it on the next try", async () => {
  vi.mocked(createGuestInvite).mockRejectedValueOnce(
    new V2ProblemError("POST /guest-invites", {
      type: "https://siloserver.org/docs/api/v2/problems/watch_party_guest_limit",
      title: "Limit",
      status: 409,
      detail: "This party has reached its guest limit.",
    } as ConstructorParameters<typeof V2ProblemError>[1]),
  );
  renderDialog();
  createLink();
  expect(await screen.findByRole("alert")).toHaveTextContent("reached its guest limit");
  createLink();
  await screen.findByLabelText("Guest link");
  expect(screen.queryByRole("alert")).toBeNull();
});

it("stops offering links at the limit and removes a guest only after asking", async () => {
  guests = [alex, invite("unused")];
  renderDialog();
  await screen.findByText("Watching");
  expect(screen.getByRole("button", { name: "Create guest link" })).toBeDisabled();
  expect(
    screen.getByText(
      "This party is full. It can have 2 guests, counting unused links for one person.",
    ),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Remove Alex" }));
  expect(endGuest).not.toHaveBeenCalled();
  const question = await screen.findByRole("alertdialog");
  fireEvent.click(within(question).getByRole("button", { name: "Remove" }));
  await waitFor(() => expect(screen.queryByText("Alex")).toBeNull());
  expect(endGuest).toHaveBeenCalledWith("room", "alex");
  expect(screen.getByRole("button", { name: "Create guest link" })).toBeEnabled();
});

it("makes a link for anyone, which takes no place and stays while people join", async () => {
  guests = [alex];
  const client = renderDialog().client;
  await screen.findByText("Alex");
  expect(screen.getByRole("radio", { name: /^One person/ })).toBeChecked();
  fireEvent.click(screen.getByRole("radio", { name: /^Anyone with the link/ }));
  expect(screen.queryByText(/^This replaces/)).toBeNull();
  createLink();
  await screen.findByText(/^Link for anyone/);
  expect(createGuestInvite).toHaveBeenCalledWith("room", true);
  expect(screen.getByRole("button", { name: "Create guest link" })).toBeEnabled();
  expect(screen.getByText(/^This replaces/)).toBeInTheDocument();
  // The link on screen says whom it lets in, whatever is chosen for the next one.
  fireEvent.click(screen.getByRole("radio", { name: /^One person/ }));
  expect(screen.getByLabelText("Guest link")).toHaveAccessibleDescription("Anyone with the link");

  guests.push({ ...alex, id: "kim", display_name: "Kim" });
  await act(() => client.refetchQueries());
  await screen.findByText("Kim");
  expect(screen.getByLabelText("Guest link")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Create guest link" })).toBeDisabled();
});

it("makes one link for a double click", async () => {
  renderDialog();
  createLink();
  createLink();
  await screen.findByLabelText("Guest link");
  expect(createGuestInvite).toHaveBeenCalledTimes(1);
  createLink();
  await waitFor(() => expect(createGuestInvite).toHaveBeenCalledTimes(2));
});

it("drops a link that arrives after the dialog was closed", async () => {
  let arrive = () => {};
  vi.mocked(createGuestInvite).mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        arrive = () => resolve({ guest: invite("late"), invite_path: LINK });
      }),
  );
  renderDialog();
  createLink();
  await waitFor(() => expect(createGuestInvite).toHaveBeenCalled());
  fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
  guests.push(invite("late"));
  await act(async () => arrive());
  // The list shows it as unused, so the host can still cancel it.
  await screen.findByText(/^Unused link/);
  expect(screen.queryByLabelText("Guest link")).toBeNull();
  expect(copyTextToClipboard).not.toHaveBeenCalled();
});

it("does not bring a used link back when its guest has left", async () => {
  const { rerender } = renderDialog();
  createLink();
  await screen.findByLabelText("Guest link");
  const members = (ids: string[]) =>
    ({
      ...room,
      members: ids.map((id) => ({ user_id: 0, profile_id: id, is_guest: true })),
    }) as unknown as WatchTogetherRoomSnapshot;
  guests = [{ ...alex, id: "new" }];
  rerender(<GuestInvites room={members(["guest:new"])} open onOpenChange={() => {}} />);
  await screen.findByText("Alex");
  expect(screen.queryByLabelText("Guest link")).toBeNull();
  guests = [];
  rerender(<GuestInvites room={members([])} open onOpenChange={() => {}} />);
  await waitFor(() => expect(screen.queryByText("Alex")).toBeNull());
  expect(screen.queryByLabelText("Guest link")).toBeNull();
});

it("drops a link that is used or cancelled without the host ever seeing its guest", async () => {
  const client = renderDialog().client;
  createLink();
  await screen.findByText(/^Unused link/);
  expect(screen.getByLabelText("Guest link")).toBeInTheDocument();
  // Cancelled in another tab, or a guest who came and left between two reads.
  guests = [];
  await act(() => client.refetchQueries());
  await waitFor(() => expect(screen.queryByLabelText("Guest link")).toBeNull());
  expect(screen.queryByRole("img", { name: "QR code for the guest link" })).toBeNull();
});

it("keeps a new link when a list asked for before it was made arrives later", async () => {
  let arrive = () => {};
  vi.mocked(listGuests).mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        arrive = () => resolve({ items: [alex], limit: 2 });
      }),
  );
  renderDialog();
  createLink();
  await screen.findByLabelText("Guest link");
  await act(async () => arrive());
  await screen.findByText("Alex");
  expect(screen.getByLabelText("Guest link")).toBeInTheDocument();
});
