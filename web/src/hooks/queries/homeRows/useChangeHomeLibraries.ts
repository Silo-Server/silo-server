import { useMutation, useQueryClient } from "@tanstack/react-query";
import { captureProfileRequestContext } from "@/api/client";
import { v2 } from "@/api/v2/request";
import {
  homeExcludedLibraryIds,
  withLibraryIdChanges,
  type ChoiceLibrary,
  type LibraryIdChanges,
} from "@/lib/homeRows/libraryChoice";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { settingWriteOptions } from "../settingWriteOffline";
import {
  invalidateSettingValueQueries,
  isDefinitiveSettingMutationRejection,
} from "../settingValues";

const KEY = SETTING_KEYS.UI_HOME_LIBRARIES;

/**
 * Changes which libraries "Libraries on Home" leaves out, and answers its list
 * before and after. The setting is written whole, so the changes go over the
 * list read from the server just before: another tab's change may not have
 * reached this one yet. The write has no version to check against, so of two
 * tabs saving in the same moment the later one still wins. Fails without
 * writing when the changes would leave out the last of `libraries`.
 */
export function useChangeHomeLibraries(libraries: readonly ChoiceLibrary[] | undefined) {
  const queryClient = useQueryClient();
  const refresh = () => invalidateSettingValueQueries(queryClient, { scope: "profile" }, KEY);
  return useMutation({
    ...settingWriteOptions,
    mutationFn: async (changes: LibraryIdChanges) => {
      // Both requests act for one profile, even if the viewer switches between them.
      const profileContext = captureProfileRequestContext() ?? undefined;
      const { items } = await v2("GET /api/v2/settings/values/effective", {
        query: { keys: [KEY] },
        profileContext,
      });
      const before = homeExcludedLibraryIds(items.find((item) => item.key === KEY)?.value);
      const after = withLibraryIdChanges(before, changes);
      if (libraries?.length && libraries.every(({ id }) => after.includes(id)))
        throw new Error("No library left on Home");
      await v2("PUT /api/v2/settings/values/{key}", {
        path: { key: KEY },
        query: { scope: "profile" },
        body: { value: { exclude_library_ids: after } },
        profileContext,
      });
      return { before, after };
    },
    onSuccess: refresh,
    onError: (error) => (isDefinitiveSettingMutationRejection(error) ? undefined : refresh()),
  });
}
