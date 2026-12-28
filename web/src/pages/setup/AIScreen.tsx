import { useRef, useState } from "react";
import { Plus, Trash2 } from "lucide-react";
import { toast } from "sonner";

import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminAICapabilities } from "@/hooks/queries/admin/chatgpt";
import {
  useAIProviderModels,
  useAIProviders,
  useDeleteAIProvider,
  type AIProvider,
} from "@/hooks/queries/admin/aiProviders";
import { useCheckAdminSettingsConnection } from "@/hooks/queries/admin/settings";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";
import { hostLabel, providerOptions } from "@/lib/aiProviders";
import { ModelField } from "@/pages/admin-settings/AIModelField";
import { AddAIProviderDialog, CapabilityChips } from "@/pages/admin-settings/AIProviders";
import { ChatGPTConnection } from "@/pages/admin-settings/ChatGPTConnection";
import { SETTINGS_BUTTON, SettingField } from "@/pages/admin-settings/SettingField";

import {
  AI_FEATURES,
  AI_JOBS,
  serves,
  startingModel,
  type AIFeature,
  type AIJobName,
} from "./aiJobs";
import { Choice } from "./ChoicesScreen";
import { AUTH_MODE_KEY, NAME_KEY } from "./questionKeys";
import { SetupForm, SetupHeading, SetupPage } from "./SetupFrame";
import { useFinishSetup } from "./useFinishSetup";

/** Stands for the ChatGPT plan; no provider's id can hold an underscore. */
const PLAN = "__chatgpt__";

type Form = ReturnType<typeof useSettingsForm>;

/** Which provider and model do one job: the admin's pick, or a sensible start. */
function useJob(name: AIJobName, form: Form, providers: AIProvider[]) {
  const job = AI_JOBS[name];
  const [picked, setPicked] = useState<string>();
  const [typed, setTyped] = useState<{ provider: string; model: string }>();
  const able = providers.filter((provider) => serves(provider, job.capability));
  const savedPlan = name === "text" && form.getPersistedValue(AUTH_MODE_KEY) === "chatgpt";
  const saved = savedPlan ? PLAN : form.getPersistedValue(job.providerKey);
  // What the environment sets can't be replaced, so it is what gets checked.
  const providerFixed = form.envVar(job.providerKey) !== undefined;
  const modelFixed = form.envVar(job.modelKey) !== undefined;
  const usable = (id: string | undefined) =>
    id === PLAN || (providerFixed ? id === saved : able.some((entry) => entry.id === id));
  const provider = [picked, saved, able[0]?.id].find(usable) ?? "";
  const plan = provider === PLAN;
  const models = useAIProviderModels(plan ? "" : provider);
  const savedModel = form.getPersistedValue(job.modelKey);
  let model: string;
  if (modelFixed) model = savedModel;
  else if (typed?.provider === provider) model = typed.model;
  else if (plan || models.isError) model = savedModel;
  else model = startingModel(models.data?.models ?? [], job.capability, savedModel);
  return {
    ...job,
    name,
    able,
    provider,
    plan,
    model: model.trim(),
    typedModel: model,
    finding: provider !== "" && !plan && models.isPending,
    /** Why the provider listed no models, such as a rejected key. */
    refusal: !plan && models.data?.success === false ? models.data.message : undefined,
    setProvider: setPicked,
    setModel: (next: string) => setTyped({ provider, model: next }),
  };
}

type Job = ReturnType<typeof useJob>;

/** What to save for a job that is in use. */
function jobSettings(job: Job): Record<string, string> {
  if (job.plan) return { [AUTH_MODE_KEY]: "chatgpt", [job.modelKey]: job.model };
  return {
    ...(job.name === "text" ? { [AUTH_MODE_KEY]: "api_key" } : {}),
    [job.providerKey]: job.provider,
    [job.modelKey]: job.model,
  };
}

const checkedAs = (job: Job) => [job.name, job.provider, job.model].join(" ");

/** The last step, which can be passed by: an AI provider and what Silo does with it. */
export function AIScreen({
  form,
  onBack,
  onFinishing,
}: {
  form: Form;
  onBack: () => void;
  /** True from the press on Finish until setup has ended or needs the admin. */
  onFinishing: (finishing: boolean) => void;
}) {
  const t = useT();
  const list = useAIProviders();
  const providers = list.data?.providers ?? [];
  const unread = list.isError && !list.data;
  const types = list.data?.types ?? [];
  const jobs: Record<AIJobName, Job> = {
    text: useJob("text", form, providers),
    speech: useJob("speech", form, providers),
    embeddings: useJob("embeddings", form, providers),
  };
  const chatGPT = useAdminAICapabilities(jobs.text.model).data?.chatgpt_sign_in === true;
  const remove = useDeleteAIProvider();
  const check = useCheckAdminSettingsConnection();
  const setup = useFinishSetup(form);

  const [switched, setSwitched] = useState<Record<string, boolean>>({});
  /** The dialog's reason to be open: a feature waiting for a provider, or none. */
  const [connecting, setConnecting] = useState<{ feature?: AIFeature } | null>(null);
  /** What the last check said, for the provider and model it was about. */
  const [problems, setProblems] = useState<Record<string, string | undefined>>({});
  const [checking, setChecking] = useState(false);
  const finishing = useRef(false);

  const ready = (feature: AIFeature) => jobs[feature.job].provider !== "";
  const isOn = (feature: AIFeature) =>
    // A feature can't stay on once its provider is removed.
    ready(feature) && (switched[feature.key] ?? form.getPersistedValue(feature.key) === "true");
  const active = AI_FEATURES.filter(isOn);
  const activeJobs = Object.values(jobs).filter((job) =>
    active.some((feature) => feature.job === job.name),
  );
  const busy = setup.busy || checking;

  function switchFeature(feature: AIFeature, on: boolean) {
    if (on && !ready(feature)) return setConnecting({ feature });
    setSwitched((current) => ({ ...current, [feature.key]: on }));
  }

  /**
   * Everything the screen shows that an admin can save, whether or not it was
   * saved before: the models that were checked have to be the ones in use.
   */
  function answers(): Record<string, string> {
    // Without the providers, what is on can't be shown or judged. Leave it.
    if (unread) return {};
    const values: Record<string, string> = {};
    for (const feature of AI_FEATURES) {
      const on = isOn(feature);
      values[feature.key] = String(on);
      if (on && form.getPersistedValue(feature.key) !== "true") Object.assign(values, feature.with);
    }
    for (const job of activeJobs) Object.assign(values, jobSettings(job));
    return Object.fromEntries(Object.entries(values).filter(([key]) => !form.envVar(key)));
  }

  /** Asks each model in use for a real answer, so nothing is left on that can't work. */
  async function problemWith(job: Job): Promise<string | undefined> {
    if (job.model === "") return job.refusal ?? t("web.setup.ai.modelRequired");
    const values = jobSettings(job);
    try {
      const result = await check.mutateAsync({
        kind: job.check,
        body: { values, dirty_keys: Object.keys(values) },
      });
      return result.success ? undefined : result.message;
    } catch (err) {
      return readableErrorText(err, t("web.admin.common.connectionCheck.failed"));
    }
  }

  /** Whether every model in use answers. */
  async function modelsWork(): Promise<boolean> {
    if (activeJobs.length === 0) return true;
    setChecking(true);
    const found = await Promise.all(
      activeJobs.map(async (job) => [checkedAs(job), await problemWith(job)] as const),
    );
    setChecking(false);
    setProblems(Object.fromEntries(found));
    return found.every(([, problem]) => !problem);
  }

  /** Without `wait`, setup ends with a restart still owed. */
  async function finish({ wait = true } = {}) {
    if (finishing.current) return;
    finishing.current = true;
    onFinishing(true);
    if (await modelsWork()) await setup.finish(answers(), { wait });
    finishing.current = false;
    onFinishing(false);
  }

  async function removeProvider(provider: AIProvider) {
    try {
      await remove.mutateAsync(provider.id);
    } catch (err) {
      toast.error(readableErrorText(err, t("web.admin.settings.ai.providers.removeFailed")));
    }
  }

  const capability = connecting?.feature && AI_JOBS[connecting.feature.job].capability;
  // Asked for by a feature, only the kinds that can do its work are listed.
  const offeredTypes = capability
    ? types.filter(
        (type) => type.capabilities.length === 0 || type.capabilities.includes(capability),
      )
    : types;
  const offersPlan = chatGPT && (!capability || capability === "chat");
  const name = form.getValue(NAME_KEY).trim();
  const words = providers.length > 0 ? [providers[0]!.name] : [name];

  let finishText = t("web.setup.choices.finish");
  if (checking) finishText = t("web.admin.common.connectionCheck.checking");
  else if (setup.busy) finishText = t("web.setup.wizard.saving");

  return (
    <SetupPage step="ai" words={words} progress={active.length > 0 ? 1 : 0.6}>
      <SetupHeading title={t("web.setup.ai.title")} lede={t("web.setup.ai.lede")} />
      {list.isPending ? (
        <div role="status" aria-label={t("common.loading")} className="space-y-4">
          <Skeleton className="h-16 w-full rounded-xl" />
          <Skeleton className="h-40 w-full rounded-xl" />
        </div>
      ) : (
        <SetupForm
          busy={busy}
          onSubmit={() => void finish()}
          actions={
            <>
              {/* Beside the buttons: the fields above are locked while it shows. */}
              <FinishNotice setup={setup} finish={finish} checking={checking} />
              <Button type="submit" size="lg" disabled={busy}>
                {finishText}
              </Button>
              <Button type="button" size="lg" variant="ghost" onClick={onBack} disabled={busy}>
                {t("common.back")}
              </Button>
              {!busy && setup.needsRestart(answers()) ? (
                <p className="setup-note basis-full">{t("web.setup.ai.restartNote")}</p>
              ) : null}
            </>
          }
        >
          {unread ? (
            <div className="setup-notice" data-tone="warn" role="alert">
              <p>{t("web.admin.settings.ai.page.loadError")}</p>
              <Button
                type="button"
                size="sm"
                variant="outline"
                className={SETTINGS_BUTTON}
                onClick={() => void list.refetch()}
              >
                {t("common.retry")}
              </Button>
            </div>
          ) : (
            <>
              <section aria-labelledby="setup-ai-provider">
                <h2 id="setup-ai-provider" className="setup-subheading">
                  {t("web.setup.ai.providerTitle")}
                </h2>
                {providers.length > 0 ? (
                  <ul className="setup-list">
                    {providers.map((provider) => (
                      <li key={provider.id} className="setup-library">
                        <div className="min-w-0 flex-1">
                          <p dir="auto" className="align-with-page truncate font-medium">
                            {provider.name}
                          </p>
                          <p dir="ltr" className="setup-path align-with-page">
                            {hostLabel(provider.base_url)}
                          </p>
                        </div>
                        <CapabilityChips capabilities={provider.capabilities} />
                        {provider.managed_by_env_var ? null : (
                          <Button
                            type="button"
                            variant="ghost"
                            size="icon"
                            disabled={remove.isPending}
                            aria-label={t("web.setup.ai.removeProvider", { name: provider.name })}
                            onClick={() => void removeProvider(provider)}
                          >
                            <Trash2 />
                          </Button>
                        )}
                      </li>
                    ))}
                  </ul>
                ) : (
                  <p className="setup-note">{t("web.setup.ai.providerNone")}</p>
                )}
                <Button
                  type="button"
                  variant="outline"
                  className="mt-4"
                  disabled={types.length === 0}
                  onClick={() => setConnecting({})}
                >
                  <Plus /> {t("web.admin.settings.ai.providers.add")}
                </Button>
              </section>

              <ul className="setup-list">
                {AI_FEATURES.map((feature) => (
                  <Choice
                    key={feature.key}
                    id={`setup-${feature.key.replaceAll(".", "-")}`}
                    label={t(feature.label)}
                    checked={isOn(feature)}
                    disabled={form.envVar(feature.key) !== undefined}
                    onChange={(on) => switchFeature(feature, on)}
                  >
                    <p>{t(feature.about)}</p>
                  </Choice>
                ))}
              </ul>

              {activeJobs.length > 0 ? (
                <section aria-labelledby="setup-ai-models">
                  <h2 id="setup-ai-models" className="setup-subheading">
                    {t("web.setup.ai.modelsTitle")}
                  </h2>
                  <div className="setup-models">
                    {activeJobs.map((job) => (
                      <JobModel
                        key={job.name}
                        job={job}
                        form={form}
                        providers={providers}
                        offersPlan={chatGPT}
                        problem={problems[checkedAs(job)]}
                      />
                    ))}
                  </div>
                </section>
              ) : null}
            </>
          )}
        </SetupForm>
      )}
      <AddAIProviderDialog
        open={connecting !== null}
        onOpenChange={(open) => {
          if (!open) setConnecting(null);
        }}
        types={offeredTypes}
        capability={capability}
        onCreated={() => {
          const feature = connecting?.feature;
          if (feature) setSwitched((current) => ({ ...current, [feature.key]: true }));
        }}
        onChooseChatGPT={
          offersPlan
            ? () => {
                jobs.text.setProvider(PLAN);
                // The plan is signed in to beside the model, which shows once
                // a feature uses it.
                const feature = connecting?.feature ?? AI_FEATURES[1]!;
                setSwitched((current) => ({ ...current, [feature.key]: true }));
              }
            : undefined
        }
      />
    </SetupPage>
  );
}

/** The model behind the features in use, and its provider when there is a choice. */
function JobModel({
  job,
  form,
  providers,
  offersPlan,
  problem,
}: {
  job: Job;
  form: Form;
  providers: AIProvider[];
  offersPlan: boolean;
  problem?: string;
}) {
  const t = useT();
  const shownProblem = problem ?? (job.model === "" ? job.refusal : undefined);
  const planOffered = job.plan || (offersPlan && job.name === "text");
  return (
    <div role="group" aria-label={t(job.label)}>
      {job.able.length + (planOffered ? 1 : 0) > 1 ? (
        <SettingField
          label={t("web.admin.settings.ai.provider.label")}
          type="select"
          value={job.provider}
          managedByEnv={form.envVar(job.providerKey)}
          onChange={job.setProvider}
          options={[
            ...(planOffered
              ? [{ value: PLAN, label: t("web.admin.settings.ai.chatgpt.plan") }]
              : []),
            ...providerOptions(providers, job.capability, job.plan ? "" : job.provider),
          ]}
        />
      ) : null}
      {job.plan ? (
        <ChatGPTConnection
          model={job.model}
          onModelChange={job.setModel}
          onConnectionConfirmed={() => void form.retryLoad()}
          onSettingsTransitionStarted={form.beginSettingsTransition}
        />
      ) : (
        <ModelField
          label={t(job.label)}
          providerID={job.provider}
          kind={job.capability}
          value={job.typedModel}
          placeholder={job.finding ? t("common.loading") : undefined}
          managedByEnv={form.envVar(job.modelKey)}
          onChange={job.setModel}
        />
      )}
      {shownProblem ? (
        <p role="alert" className="text-destructive py-1.5 text-sm wrap-anywhere">
          {shownProblem}
        </p>
      ) : null}
    </div>
  );
}

/** Why setup hasn't ended yet: a restart on its way or missing, or a failed save. */
function FinishNotice({
  setup,
  finish,
  checking,
}: {
  setup: ReturnType<typeof useFinishSetup>;
  finish: (options?: { wait?: boolean }) => Promise<void>;
  checking: boolean;
}) {
  const t = useT();
  if (setup.restarting === "restarting") {
    return (
      <div className="setup-notice" role="status">
        <h2>{t("web.setup.ai.restartingTitle")}</h2>
        <p>{t("web.setup.ai.restartingBody")}</p>
      </div>
    );
  }
  if (setup.restarting !== "idle") {
    // The page can be edited again once the wait is over, so what follows
    // saves it once more.
    const held = setup.restarting === "held";
    return (
      <div className="setup-notice" data-tone="warn" role="alert">
        <h2>{t("web.setup.storage.restartSlowTitle")}</h2>
        <p>{t("web.setup.storage.restartSlowBody")}</p>
        <div className="flex flex-wrap gap-2">
          {held ? (
            <Button type="button" size="sm" disabled={checking} onClick={() => void finish()}>
              {t("web.setup.media.restart")}
            </Button>
          ) : null}
          <Button
            type="button"
            size="sm"
            variant="outline"
            className={SETTINGS_BUTTON}
            disabled={checking}
            onClick={held ? () => void finish({ wait: false }) : setup.stopWaiting}
          >
            {t("web.setup.ai.finishAnyway")}
          </Button>
        </div>
      </div>
    );
  }
  if (!setup.error) return null;
  return (
    <div className="setup-notice" data-tone="warn" role="alert">
      <p>{setup.error.message}</p>
      {setup.error.reload ? (
        <Button
          type="button"
          size="sm"
          variant="outline"
          className={SETTINGS_BUTTON}
          onClick={setup.reload}
        >
          {t("web.setup.choices.reload")}
        </Button>
      ) : null}
    </div>
  );
}
