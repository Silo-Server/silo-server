import { useMemo } from "react";

import { userApiKeysEnabled } from "@/api/v2/personalApiKeys";
import { useOnboardingCapabilities } from "@/hooks/queries/onboarding";
import { usePersonalApiKeyScopes, usePersonalApiKeys } from "@/hooks/queries/personalApiKeys";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useAppLanguage } from "@/i18n";
import { visibleUserSettingsGroups, type UserSettingsNavGroup } from "@/lib/userSettingsNav";

/** The personal settings pages the signed-in profile can open, grouped. */
export function useUserSettingsGroups(): UserSettingsNavGroup[] {
  const { profile } = useCurrentProfile();
  const actingAdmin = useIsActingAdmin();
  const canManageProfiles = actingAdmin || profile?.is_primary === true;
  const requestsEnabled = useRequestFeatureStatus().data?.requests_enabled === true;
  const scopes = usePersonalApiKeyScopes();
  const userKeysEnabled = userApiKeysEnabled(scopes.data);
  // A profile that cannot create keys here asks whether it still holds some,
  // also when the scopes request failed, so a key holder can still revoke.
  const keys = usePersonalApiKeys(
    profile?.id ?? "",
    Boolean(profile) && !scopes.isPending && scopes.data?.available !== false && !userKeysEnabled,
  );
  const holdsKeys = (keys.data?.pages[0]?.items.length ?? 0) > 0;
  const compactOnboarding =
    useOnboardingCapabilities({ enabled: Boolean(profile) }).data?.compact_flow === true;
  // The labels are translated when built, so a language change rebuilds them.
  const language = useAppLanguage();

  return useMemo(
    () =>
      visibleUserSettingsGroups({
        canManageProfiles,
        requestsEnabled,
        apiKeys: { userKeysEnabled, holdsKeys },
        compactOnboarding,
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- `language` changes what t() returns inside.
    [canManageProfiles, requestsEnabled, userKeysEnabled, holdsKeys, compactOnboarding, language],
  );
}
