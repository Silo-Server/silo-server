import { useMemo } from "react";

import { usePersonalApiKeyScopes, usePersonalApiKeys } from "@/hooks/queries/personalApiKeys";
import { useRequestFeatureStatus } from "@/hooks/queries/useRequests";
import { useAuth } from "@/hooks/useAuth";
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
  const accountIsAdmin = useAuth().user?.role === "admin";
  const scopes = usePersonalApiKeyScopes().data;
  const userKeysEnabled = scopes?.available === true && scopes.user_keys_enabled;
  // Only an account that cannot create keys asks whether it still holds some.
  const keys = usePersonalApiKeys(
    profile?.id ?? "",
    Boolean(profile) && scopes !== undefined && !accountIsAdmin && !userKeysEnabled,
  );
  const holdsKeys = (keys.data?.pages[0]?.items.length ?? 0) > 0;
  // The labels are translated when built, so a language change rebuilds them.
  const language = useAppLanguage();

  return useMemo(
    () =>
      visibleUserSettingsGroups({
        canManageProfiles,
        requestsEnabled,
        apiKeys: { accountIsAdmin, userKeysEnabled, holdsKeys },
      }),
    // eslint-disable-next-line react-hooks/exhaustive-deps -- `language` changes what t() returns inside.
    [canManageProfiles, requestsEnabled, accountIsAdmin, userKeysEnabled, holdsKeys, language],
  );
}
