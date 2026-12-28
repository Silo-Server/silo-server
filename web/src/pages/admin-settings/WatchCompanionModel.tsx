import { useState } from "react";
import { toast } from "sonner";

import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import { AdvancedSection } from "@/components/settings/AdvancedSection";
import { Button } from "@/components/ui/button";
import type { AIProvider } from "@/hooks/queries/admin/aiProviders";
import { useAdminAICapabilities, type useChatGPTModels } from "@/hooks/queries/admin/chatgpt";
import { useCheckAdminSettingsConnection } from "@/hooks/queries/admin/settings";
import { useDebounce } from "@/hooks/useDebounce";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { ModelField } from "./AIModelField";
import { ReasoningLevelField, ServiceTierField } from "./AITextModelFields";
import { SettingField } from "./SettingField";
import { WATCH_COMPANION_MODEL_KEYS } from "./watchCompanionModelKeys";

/** The ChatGPT model select's value for using the text model; a select option can't be empty. */
const SHARED_MODEL = "__shared__";

/**
 * The Watch Companion's own text model, asked at the shared text provider.
 * Left empty, recaps and answers use the text model with its reasoning level
 * and service tier, so the other two rows show only once a model is set.
 */
export function WatchCompanionModel({
  form,
  chatGPT,
  chatGPTModels,
  provider,
  sharedModel,
  onChecked,
}: {
  form: ReturnType<typeof useSettingsForm>;
  chatGPT: boolean;
  chatGPTModels: NonNullable<ReturnType<typeof useChatGPTModels>["data"]>["models"];
  /** The text provider in use, or undefined when none is chosen. */
  provider: AIProvider | undefined;
  sharedModel: string;
  /** Called after a check, which can pause or resume the ChatGPT account. */
  onChecked: () => void;
}) {
  const t = useT();
  const [modelKey, effortKey, tierKey] = WATCH_COMPANION_MODEL_KEYS;
  const model = form.getValue(modelKey);
  const effort = form.getValue(effortKey);
  const tier = form.getValue(tierKey);
  const capabilities = useAdminAICapabilities(useDebounce(model, 300));
  const check = useCheckAdminSettingsConnection();
  const [testing, setTesting] = useState(false);
  const dirty = WATCH_COMPANION_MODEL_KEYS.some((key) => form.isDirty(key));
  const tiers =
    !chatGPT && provider?.type === "openai" ? (capabilities.data?.openai_service_tiers ?? []) : [];

  // The text model check, asked with the companion's model in its place.
  async function test() {
    const authority = captureProfileRequestContext();
    if (!authority) return;
    const base = form.buildConnectionCheckRequest([
      "ai.text_provider_id",
      "ai.auth_mode",
      "ai.chat_model",
      "ai.reasoning_effort",
      "ai.service_tier",
    ]);
    const own = {
      "ai.chat_model": model.trim(),
      "ai.reasoning_effort": effort,
      "ai.service_tier": tier,
    };
    setTesting(true);
    try {
      const result = await check.mutateAsync({
        kind: "ai_chat",
        body: {
          values: { ...base.values, ...own },
          dirty_keys: [...new Set([...(base.dirty_keys ?? []), ...Object.keys(own)])],
        },
      });
      if (!isCapturedProfileAuthorityActive(authority)) return;
      if (result.success) toast.success(result.message);
      else toast.error(result.message);
    } catch (error) {
      if (!isCapturedProfileAuthorityActive(authority)) return;
      toast.error(
        error instanceof Error ? error.message : t("web.admin.settings.ai.page.textCheckFailed"),
      );
    } finally {
      setTesting(false);
      if (isCapturedProfileAuthorityActive(authority)) onChecked();
    }
  }

  return (
    <AdvancedSection
      id="ai.watch-companion-model"
      title={t("web.admin.settings.ai.companionModel.title")}
      defaultOpen={model !== ""}
      forceOpen={dirty}
    >
      {chatGPT ? (
        <SettingField
          label={t("web.admin.settings.ai.model.label")}
          type="select"
          value={model || SHARED_MODEL}
          description={t("web.admin.settings.ai.companionModel.description")}
          onChange={(next) => form.setValue(modelKey, next === SHARED_MODEL ? "" : next)}
          options={[
            {
              value: SHARED_MODEL,
              label: t("web.admin.settings.ai.companionModel.shared", { model: sharedModel }),
            },
            ...chatGPTModels.map((candidate) => ({
              value: candidate.id,
              label: candidate.name || candidate.id,
            })),
            ...(model && !chatGPTModels.some((candidate) => candidate.id === model)
              ? [{ value: model, label: model, disabled: true }]
              : []),
          ]}
        />
      ) : (
        <ModelField
          label={t("web.admin.settings.ai.model.label")}
          description={t("web.admin.settings.ai.companionModel.description")}
          providerID={provider?.id ?? ""}
          kind="chat"
          value={model}
          onChange={(next) => form.setValue(modelKey, next)}
          placeholder={t("web.admin.settings.ai.companionModel.shared", { model: sharedModel })}
        />
      )}
      {/* Staged edits stay in view when the model is cleared, so Save never writes one unseen. */}
      {(model !== "" || form.isDirty(effortKey) || form.isDirty(tierKey)) && (
        <>
          <ReasoningLevelField
            value={effort}
            levels={capabilities.data?.reasoning_levels ?? []}
            onChange={(next) => form.setValue(effortKey, next)}
          />
          {(tiers.length > 0 || form.isDirty(tierKey)) && (
            <ServiceTierField
              value={tier}
              savedValue={form.getPersistedValue(tierKey)}
              tiers={tiers}
              onChange={(next) => form.setValue(tierKey, next)}
            />
          )}
          <div className="flex justify-end py-3.5">
            <Button
              type="button"
              size="sm"
              variant="secondary"
              disabled={testing || model.trim() === "" || (!chatGPT && !provider)}
              onClick={() => void test()}
            >
              {testing
                ? t("web.admin.settings.ai.companionModel.testing")
                : t("web.admin.settings.ai.companionModel.test")}
            </Button>
          </div>
        </>
      )}
    </AdvancedSection>
  );
}
