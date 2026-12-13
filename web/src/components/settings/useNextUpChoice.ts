import { useIsMutating, useMutation } from "@tanstack/react-query";
import { toastSettingWriteError } from "@/hooks/queries/settingWriteOffline";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { useT } from "@/i18n";
import type { SettingKey } from "@/lib/settingsContract";
import { nextUpPickerWrites } from "./nextUpPicker";

const choiceKey = ["settings", "next-up-choice"] as const;

type Save = (key: SettingKey, value: unknown, assertActive: () => void) => Promise<void>;

/** Serialize the two parts of a choice across both settings screens. */
export function useNextUpChoice(
  offOffered: boolean,
  save: Save,
  reset?: (assertActive: () => void) => Promise<void>,
) {
  const t = useT();
  // Keep both writes together in the mutation cache. Reopening Playback must
  // not let a new Off choice race the previous choice's final enable write.
  const saving = useIsMutating({ mutationKey: choiceKey }) > 0;
  const { mutate } = useMutation({
    mutationKey: choiceKey,
    networkMode: "always",
    mutationFn: async ({
      choice,
      assertActive,
    }: {
      choice: string | null;
      assertActive: () => void;
    }) => {
      if (choice === null) return reset?.(assertActive);
      for (const [key, next] of nextUpPickerWrites(choice, offOffered)) {
        assertActive();
        await save(key, next, assertActive);
      }
    },
    onError: (error) => {
      if (error instanceof StaleApiRequestContextError) return;
      toastSettingWriteError(error, t("web.settings.playback.saveFailed"));
    },
  });
  // A profile switch can happen between the two writes or before an override clear.
  const choose = (choice: string | null) => {
    const profile = captureProfileRequestContext();
    const assertActive = () => {
      if (!profile || !isCapturedProfileAuthorityActive(profile)) {
        throw new StaleApiRequestContextError();
      }
    };
    mutate({ choice, assertActive });
  };
  return { saving, choose };
}
