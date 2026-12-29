// @vitest-environment jsdom

import { act } from "react";
import type { ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { Profile } from "@/api/types";

const mocks = vi.hoisted(() => ({
  useProfiles: vi.fn(),
  useAuth: vi.fn(),
  navigate: vi.fn(),
  searchParams: new URLSearchParams(),
}));

vi.mock("react-router", async () => {
  const actual = await vi.importActual<typeof import("react-router")>("react-router");
  return {
    ...actual,
    useNavigate: () => mocks.navigate,
    useSearchParams: () => [mocks.searchParams, vi.fn()],
  };
});

vi.mock("@/hooks/queries/profiles", () => ({
  useProfiles: (...args: unknown[]) => mocks.useProfiles(...args),
}));

vi.mock("@/hooks/queries/libraries", () => ({
  useAvailableUserLibraries: () => ({ data: [], isLoading: false }),
  listUserLibraries: vi.fn(),
}));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: (...args: unknown[]) => mocks.useAuth(...args),
}));

vi.mock("@/components/profiles/ProfileEditorDialog", () => ({ ProfileEditorDialog: () => null }));

vi.mock("@/components/profiles/ProfilePinDialog", () => ({
  ProfilePinDialog: ({
    profile,
    onVerified,
  }: {
    profile: Profile | null;
    onVerified: (profile: Profile, token: string) => void;
  }) =>
    profile ? (
      <button type="button" onClick={() => onVerified(profile, "verified-token")}>
        confirm-pin
      </button>
    ) : null,
}));

import { markCriticalContentLoaded, useCriticalContentLoaded } from "@/lib/startupPriority";
import Profiles from "./Profiles";

function makeProfile(overrides: Partial<Profile> = {}): Profile {
  return {
    id: "profile-1",
    name: "Main",
    avatar: "",
    has_pin: false,
    is_child: false,
    is_primary: false,
    max_content_rating: "",
    quality_preference: "auto",
    language: "en",
    subtitle_language: "",
    subtitle_mode: "auto",
    show_forced_subtitles: true,
    auto_skip_intro: false,
    auto_skip_credits: false,
    library_restrictions_enabled: false,
    allowed_library_ids: null,
    max_playback_quality: "",
    created_at: "2026-04-06T00:00:00Z",
    updated_at: "2026-04-06T00:00:00Z",
    ...overrides,
  };
}

function findButton(container: HTMLElement, label: string) {
  return Array.from(container.querySelectorAll("button")).find((button) =>
    button.textContent?.trim().includes(label),
  );
}

async function click(element: Element | undefined) {
  if (!element) {
    throw new Error("element not found");
  }

  await act(async () => {
    element.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  });
}

describe("Profiles", () => {
  let container: HTMLDivElement;
  let root: Root;
  let selectProfile: ReturnType<typeof vi.fn>;
  let verifyProfilePin: ReturnType<typeof vi.fn>;

  beforeEach(() => {
    (
      globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }
    ).IS_REACT_ACT_ENVIRONMENT = true;
    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);

    selectProfile = vi.fn();
    verifyProfilePin = vi.fn().mockResolvedValue({
      valid: true,
      profile_token: "verified-token",
    });

    mocks.useProfiles.mockReset();
    mocks.useAuth.mockReset();
    mocks.navigate.mockReset();
    mocks.searchParams = new URLSearchParams();

    mocks.useProfiles.mockReturnValue({
      data: [makeProfile(), makeProfile({ id: "profile-2", name: "Guest" })],
      isLoading: false,
      dataUpdatedAt: 1,
      maxProfiles: null,
    });
    mocks.useAuth.mockReturnValue({
      selectProfile,
      verifyProfilePin,
      logout: vi.fn(),
    });
  });

  afterEach(async () => {
    await act(async () => {
      root.unmount();
    });
    container.remove();
  });

  async function render(ui: ReactNode) {
    await act(async () => {
      root.render(ui);
    });
  }

  it("holds background reads at profile selection even after the picker fallback, then releases them on Home or timeout", async () => {
    vi.useFakeTimers();
    function Badge() {
      const first = useCriticalContentLoaded();
      const settled = useCriticalContentLoaded("rows-settled");
      return <output>{settled ? "ready" : first ? "first" : "waiting"}</output>;
    }
    try {
      await render(
        <>
          <Profiles />
          <Badge />
        </>,
      );
      await act(() => vi.advanceTimersByTimeAsync(2000));
      expect(container.querySelector("output")).toHaveTextContent("ready");
      await click(findButton(container, "Main"));
      expect(container.querySelector("output")).toHaveTextContent("waiting");
      await act(() => markCriticalContentLoaded());
      expect(container.querySelector("output")).toHaveTextContent("first");
      await act(() => vi.advanceTimersByTimeAsync(2000));
      expect(container.querySelector("output")).toHaveTextContent("ready");
      mocks.searchParams = new URLSearchParams("redirect=%2F%3Ftab%3Dhome");
      await render(
        <>
          <Profiles />
          <Badge />
        </>,
      );
      await click(findButton(container, "Guest"));
      expect(container.querySelector("output")).toHaveTextContent("waiting");
      await act(() => vi.advanceTimersByTimeAsync(2000));
      expect(container.querySelector("output")).toHaveTextContent("ready");
    } finally {
      vi.useRealTimers();
    }
  });

  it("verifies locked profiles before entering the app", async () => {
    const lockedProfile = makeProfile({
      id: "profile-2",
      name: "Kids",
      has_pin: true,
    });
    mocks.useProfiles.mockReturnValue({
      data: [makeProfile(), lockedProfile],
      isLoading: false,
      maxProfiles: null,
    });

    await render(<Profiles />);

    await click(findButton(container, "Kids"));
    await click(findButton(container, "confirm-pin"));

    expect(selectProfile).toHaveBeenCalledWith(lockedProfile, "verified-token");
    expect(mocks.navigate).toHaveBeenCalledWith("/");
  });

  it("returns to the sanitized redirect target after selecting a profile", async () => {
    mocks.searchParams = new URLSearchParams("redirect=%2Frooms%2Fabc%3Froom_token%3Dxyz");

    await render(<Profiles />);

    await click(findButton(container, "Main"));

    expect(selectProfile).toHaveBeenCalled();
    expect(mocks.navigate).toHaveBeenCalledWith("/rooms/abc?room_token=xyz", { replace: true });
  });

  it("ignores unsafe redirect targets when selecting a profile", async () => {
    mocks.searchParams = new URLSearchParams("redirect=https%3A%2F%2Fevil.example");

    await render(<Profiles />);

    await click(findButton(container, "Main"));

    expect(mocks.navigate).toHaveBeenCalledWith("/");
  });
});
