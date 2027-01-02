import { useState } from "react";
import { useNavigate, useSearchParams } from "react-router";
import { Lock, Plus, UserCog } from "lucide-react";
import { toast } from "sonner";

import {
  captureProfileRequestContextAs,
  captureSessionIdentity,
  isSessionIdentityCurrent,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import type { Profile, UserLibrary } from "@/api/types";
import { ProfileEditorDialog } from "@/components/profiles/ProfileEditorDialog";
import { ProfilePinDialog } from "@/components/profiles/ProfilePinDialog";
import { pinLockoutMessage } from "@/components/profiles/pinLockout";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import { Avatar, AvatarFallback, AvatarImage } from "@/components/ui/avatar";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useAuth } from "@/hooks/useAuth";
import { listUserLibraries, useAvailableUserLibraries } from "@/hooks/queries/libraries";
import { homeLayoutQueryOptions } from "@/hooks/queries/sections";
import { beginHomeLoad } from "@/lib/startupPriority";
import { queryClient } from "@/lib/query-client";
import { useProfiles } from "@/hooks/queries/profiles";
import { sanitizeAuthRedirect } from "@/lib/authRedirect";
import { personId, returnPage } from "@/lib/pageOwner";
import { canAddProfile } from "@/lib/profile-management";
import { useT, type MessageKey } from "@/i18n";
import { getInitial } from "@/lib/text";

type ManagePurpose = "add" | "manage";
/** What a PIN prompt on the picker unlocks. */
type PinPurpose = "select" | ManagePurpose;

const PIN_PURPOSE_DESCRIPTIONS: Partial<Record<PinPurpose, MessageKey>> = {
  add: "web.profiles.picker.addNeedsPin",
  manage: "web.profiles.picker.manageNeedsPin",
};

/** A new profile being created as the verified primary profile. */
interface AddProfileSession {
  profileContext: ProfileRequestContextSnapshot;
  libraries: UserLibrary[];
}

export default function Profiles() {
  const t = useT();
  const {
    data: profiles = [],
    isLoading: profilesLoading,
    dataUpdatedAt: profilesLoadedAt,
    isFetchedAfterMount: profilesSettledHere,
    error: profilesError,
    isFetching: profilesFetching,
    refetch: refetchProfiles,
    avatarUploadEnabled,
    maxAdvisoryAgeSupported,
    requireAdvisoryAgeSupported,
    farmAvatarsSupported,
    requestsAllowedSupported,
    excludedTagsSupported,
    maxProfiles,
  } = useProfiles();
  const { data: libraries = [], isLoading: librariesLoading } = useAvailableUserLibraries();
  const [editorOpen, setEditorOpen] = useState(false);
  const [pinRequest, setPinRequest] = useState<{ profile: Profile; purpose: PinPurpose } | null>(
    null,
  );
  const [addSession, setAddSession] = useState<AddProfileSession | null>(null);
  const [preparingAdd, setPreparingAdd] = useState(false);
  const { user, selectProfile, verifyProfilePin, logout, isImpersonating } = useAuth();
  const navigate = useNavigate();
  const [searchParams] = useSearchParams();
  const redirectTarget = sanitizeAuthRedirect(searchParams.get("redirect"));

  useDocumentTitle(t("web.profiles.picker.documentTitle"));

  // Until one read succeeds (it failed, it is retrying after a failure, or an
  // offline browser is holding it) an empty list is not an account with no
  // profiles: offer a retry, not the first profile. A failed refresh after a
  // successful read keeps the list it has. The skeleton covers the picker's
  // own first read, even when the list failed on another screen before it
  // opened; once a read fails here, Try again keeps the retry screen up.
  const profilesUnread = profilesLoadedAt === 0;
  const isLoading =
    (profilesLoading && !profilesSettledHere) || (librariesLoading && !profilesUnread);
  const pinPurposeDescription = pinRequest
    ? PIN_PURPOSE_DESCRIPTIONS[pinRequest.purpose]
    : undefined;

  function enterApp(profile: Profile) {
    const target = redirectTarget ?? returnPage(personId(user, profile)) ?? "/";
    // Home is next: ask for its layout now rather than once it has mounted.
    if (target.split(/[?#]/, 1)[0] === "/") {
      beginHomeLoad();
      void queryClient.prefetchQuery(homeLayoutQueryOptions(queryClient));
    }
    // Use a redirect only once so Back can't send another profile there.
    if (redirectTarget) navigate(target, { replace: true });
    else navigate(target);
  }

  function handleSelect(profile: Profile) {
    // View-as opens a locked profile without its PIN; the server allows it too.
    if (profile.has_pin && !isImpersonating) {
      setPinRequest({ profile, purpose: "select" });
      return;
    }

    selectProfile(profile);
    enterApp(profile);
  }

  // Adding and managing profiles verify the household's primary profile
  // first, as the apps do: its PIN when it has one. The server decides
  // whether the account may manage profiles at all.
  function startManaging(purpose: ManagePurpose) {
    const primary = profiles.find((profile) => profile.is_primary);
    if (!primary) {
      toast.error(t("web.profiles.picker.primaryMissing"));
      return;
    }
    if (primary.has_pin) {
      setPinRequest({ profile: primary, purpose });
      return;
    }
    void continueManaging(purpose, primary, null);
  }

  async function continueManaging(
    purpose: ManagePurpose,
    primary: Profile,
    profileToken: string | null,
  ) {
    if (purpose === "manage") {
      selectProfile(primary, profileToken ?? undefined);
      navigate("/settings/profiles");
      return;
    }

    // The new profile is created as the primary profile without selecting
    // it, so the browser's profile stays as it was and the person still
    // picks who's watching. The editor lists the primary's libraries, not
    // those of a profile this browser may still remember.
    const profileContext = captureProfileRequestContextAs(primary.id, profileToken);
    if (!profileContext) {
      toast.error(t("web.profiles.picker.sessionEnded"));
      return;
    }
    setPreparingAdd(true);
    try {
      const libraries = await listUserLibraries({ profileContext, includeHidden: true });
      setAddSession({ profileContext, libraries });
    } catch (err) {
      if (!(err instanceof StaleApiRequestContextError)) {
        toast.error(t("web.profiles.picker.addFormFailed"));
      }
    } finally {
      setPreparingAdd(false);
    }
  }

  function handlePinVerified(profile: Profile, profileToken: string) {
    const purpose = pinRequest?.purpose ?? "select";
    setPinRequest(null);
    if (purpose === "select") {
      selectProfile(profile, profileToken);
      enterApp(profile);
      return;
    }
    void continueManaging(purpose, profile, profileToken);
  }

  async function handleCreateSuccess(
    profile: Profile,
    context: {
      pin: string;
    },
  ) {
    if (context.pin === "") {
      selectProfile(profile);
      enterApp(profile);
      return;
    }

    const session = captureSessionIdentity();
    try {
      const response = await verifyProfilePin(profile.id, context.pin);
      if (!isSessionIdentityCurrent(session)) return;
      if (response.valid && response.profile_token) {
        selectProfile(profile, response.profile_token);
        enterApp(profile);
        return;
      }
    } catch (err) {
      if (!isSessionIdentityCurrent(session)) return;
      const lockout = pinLockoutMessage(err);
      if (lockout) {
        toast.error(t("web.profiles.picker.createdLockout", { lockout }));
        return;
      }
      // fall through to the toast below
    }

    toast.error(t("web.profiles.picker.createdPinFailed"));
  }

  if (isLoading) {
    return (
      <div className="auth-shell flex-col gap-8">
        <Skeleton className="h-12 w-64" />
        <div className="flex flex-wrap justify-center gap-5">
          {Array.from({ length: 3 }).map((_, index) => (
            <div key={index} className="flex w-[148px] flex-col items-center gap-3 p-5">
              <Skeleton className="h-20 w-20 rounded-full" />
              <Skeleton className="h-4 w-16 rounded" />
            </div>
          ))}
        </div>
      </div>
    );
  }

  if (profilesUnread) {
    return (
      <div className="auth-shell flex-col gap-6">
        <div className="relative z-10 flex flex-col items-center gap-6">
          <div className="w-full max-w-md space-y-3 text-center">
            <h1 className="text-xl font-semibold tracking-tight sm:text-2xl">
              {t("web.auth.quickConnect.loadFailed")}
            </h1>
            <p className="text-muted-foreground text-sm">{loadErrorDescription(profilesError)}</p>
          </div>

          <Button onClick={() => void refetchProfiles()} disabled={profilesFetching}>
            {t("common.tryAgain")}
          </Button>

          <Button variant="outline" size="sm" onClick={logout}>
            {t("common.signOut")}
          </Button>
        </div>
      </div>
    );
  }

  if (profiles.length === 0) {
    return (
      <div className="auth-shell flex-col gap-6">
        <div className="relative z-10 flex flex-col items-center gap-6">
          <div className="w-full max-w-md space-y-3 text-center">
            <h1 className="page-title text-[clamp(2.1rem,6vw,4rem)]">
              {t("web.profiles.picker.firstTitle")}
            </h1>
            <p className="text-muted-foreground text-sm">{t("web.profiles.picker.firstHint")}</p>
          </div>

          <Button onClick={() => setEditorOpen(true)}>
            <Plus className="h-4 w-4" />
            {t("web.profiles.picker.create")}
          </Button>

          <Button variant="outline" size="sm" onClick={logout}>
            {t("common.signOut")}
          </Button>
        </div>

        <ProfileEditorDialog
          open={editorOpen}
          createsPrimary
          libraries={libraries}
          avatarUploadEnabled={avatarUploadEnabled}
          advisoryAgeSupported={maxAdvisoryAgeSupported}
          requireAdvisoryAgeSupported={requireAdvisoryAgeSupported}
          farmAvatarsSupported={farmAvatarsSupported}
          requestsAllowedSupported={requestsAllowedSupported}
          excludedTagsSupported={excludedTagsSupported}
          onOpenChange={setEditorOpen}
          onSaveSuccess={(profile, context) => void handleCreateSuccess(profile, context)}
        />
      </div>
    );
  }

  return (
    <div className="auth-shell flex-col gap-8">
      <div className="relative z-10 text-center">
        <h1 className="page-title text-[clamp(2.2rem,7vw,4.5rem)]">
          {t("web.profiles.picker.title")}
        </h1>
      </div>

      <div className="relative z-10 flex max-w-5xl flex-wrap justify-center gap-5">
        {profiles.map((profile) => (
          <div key={profile.id} className="group relative">
            <button
              onClick={() => handleSelect(profile)}
              disabled={preparingAdd}
              aria-label={
                profile.has_pin
                  ? t("web.profiles.picker.pinProtected", { name: profile.name })
                  : profile.name
              }
              className="surface-panel hover:border-primary flex w-[148px] flex-col items-center gap-3 rounded-[1.75rem] p-5 transition-all duration-150 hover:-translate-y-1"
            >
              <div className="relative">
                <Avatar className="ring-border group-hover:ring-primary/30 h-20 w-20 ring-2 transition-colors">
                  {profile.avatar_url ? <AvatarImage src={profile.avatar_url} alt="" /> : null}
                  <AvatarFallback className="bg-surface text-primary text-2xl font-bold">
                    {getInitial(profile.name)}
                  </AvatarFallback>
                </Avatar>
                {profile.has_pin ? (
                  <span className="bg-surface border-border text-muted-foreground absolute -end-0.5 -bottom-0.5 flex h-6 w-6 items-center justify-center rounded-full border">
                    <Lock className="h-3 w-3" aria-hidden="true" />
                  </span>
                ) : null}
              </div>
              <span className="text-sm font-medium">{profile.name}</span>
            </button>
          </div>
        ))}
        {canAddProfile(profiles.length, maxProfiles) ? (
          <button
            type="button"
            onClick={() => startManaging("add")}
            disabled={preparingAdd}
            className="group border-border hover:border-primary text-muted-foreground hover:text-foreground flex w-[148px] flex-col items-center gap-3 rounded-[1.75rem] border-2 border-dashed p-5 transition-all duration-150 hover:-translate-y-1 disabled:pointer-events-none disabled:opacity-60"
          >
            <span className="border-border group-hover:border-primary/40 flex h-20 w-20 items-center justify-center rounded-full border-2 transition-colors">
              <Plus className="h-8 w-8" aria-hidden="true" />
            </span>
            <span className="text-sm font-medium">{t("web.profiles.picker.add")}</span>
          </button>
        ) : null}
      </div>

      <div className="relative z-10 mt-2 flex flex-wrap justify-center gap-3">
        <Button
          variant="outline"
          size="sm"
          onClick={() => startManaging("manage")}
          disabled={preparingAdd}
        >
          <UserCog className="h-4 w-4" />
          {t("web.profiles.picker.manage")}
        </Button>
        <Button variant="outline" size="sm" onClick={logout}>
          {t("common.signOut")}
        </Button>
      </div>

      <ProfilePinDialog
        profile={pinRequest?.profile ?? null}
        description={pinPurposeDescription ? t(pinPurposeDescription) : undefined}
        onClose={() => setPinRequest(null)}
        onVerified={handlePinVerified}
        verifyPin={verifyProfilePin}
      />

      <ProfileEditorDialog
        open={addSession !== null}
        libraries={addSession?.libraries ?? []}
        avatarUploadEnabled={avatarUploadEnabled}
        advisoryAgeSupported={maxAdvisoryAgeSupported}
        requireAdvisoryAgeSupported={requireAdvisoryAgeSupported}
        farmAvatarsSupported={farmAvatarsSupported}
        requestsAllowedSupported={requestsAllowedSupported}
        excludedTagsSupported={excludedTagsSupported}
        profileContext={addSession?.profileContext}
        onOpenChange={(open) => {
          if (!open) {
            setAddSession(null);
          }
        }}
      />
    </div>
  );
}
