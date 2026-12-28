import { useEffect, useEffectEvent, useId, useRef, useState } from "react";

import {
  getRequestRuleForm,
  type RequestRule,
  type RequestRuleForm,
  type RequestRuleMediaType,
} from "@/api/requestRules";
import type { RequestSystemForm } from "@/api/requestSystem";
import {
  isRequestEditorConflict,
  requestValidationErrors,
  type RequestRouteConditions,
} from "@/api/v2/adminRequests";
import { v2ErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { useFocusRequestField } from "@/components/requests/useFocusRequestField";
import { RequestFormFields } from "@/components/requests/RequestFormFields";
import { Button } from "@/components/ui/button";
import { DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Skeleton } from "@/components/ui/skeleton";
import { useRequestRule, useSaveRequestRule } from "@/hooks/queries/admin/requestRules";
import { englishText, useT } from "@/i18n";
import {
  hasUnknownRequiredField,
  initialValues,
  missingFields,
  sameQuestions,
  submittedValues,
  visibleFields,
  type RequestFieldValue,
  type RequestFormValues,
  type RequestInputField,
} from "@/lib/requestForm";

import { FieldError } from "./RequestRouteFields";
import { RuleConditionsEditor, type ConditionLookups } from "./RequestRuleConditions";
import {
  autoRuleName,
  conditionRows,
  rowsToConditions,
  type ConditionRow,
  type RoutingNames,
} from "./requestRoutingModel";

const VALUES = "values.";

interface EditorProps {
  mediaType: RequestRuleMediaType;
  /** The name of the plugin that runs requests. */
  plugin: string;
  lookups: ConditionLookups;
  names: RoutingNames;
  /** Called after a save, with the ID of a rule that was added, and on cancel. */
  onDone: (addedId?: string) => void;
}

/** What the plugin lets a rule set, read again whenever a choice changes it. */
function useRuleForm(mediaType: string, saved: RequestFormValues) {
  const [answer, setAnswer] = useState<RequestRuleForm | null>(null);
  const [values, setValues] = useState(saved);
  const [failure, setFailure] = useState<unknown>(null);
  const [reading, setReading] = useState(true);
  const stored = useRef(saved);
  const latest = useRef(values);
  const readWith = useRef(values);
  const request = useRef<AbortController | null>(null);

  async function read(current: RequestFormValues) {
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    readWith.current = current;
    setReading(true);
    setFailure(null);
    try {
      const next = await getRequestRuleForm(mediaType, current, controller.signal);
      if (controller.signal.aborted) return;
      // What was changed while the form was read counts too.
      const kept = initialValues(next.form, latest.current, stored.current);
      readWith.current = initialValues(next.form, current, stored.current);
      latest.current = kept;
      setAnswer(next);
      setValues(kept);
    } catch (error) {
      if (controller.signal.aborted) return;
      setFailure(error);
    }
    setReading(false);
  }

  const readFirst = useEffectEvent(() => void read(saved));
  useEffect(() => {
    readFirst();
    return () => request.current?.abort();
  }, []);

  const send = (all: RequestFormValues) => (answer ? submittedValues(answer.form, all) : all);

  return {
    form: answer?.form,
    problems: answer?.field_errors ?? {},
    values,
    reading,
    failure,
    readAgain: () => void read(latest.current),
    /** Starts over from the rule's values as they are saved now. */
    restart(from: RequestFormValues) {
      stored.current = from;
      latest.current = from;
      setAnswer(null);
      setValues(from);
      void read(from);
    },
    change(field: RequestInputField, value: RequestFieldValue) {
      const next = { ...latest.current, [field.id]: value };
      latest.current = next;
      setValues(next);
      setAnswer((current) => {
        const { [field.id]: _changed, ...problems } = current?.field_errors ?? {};
        return current && { ...current, field_errors: problems };
      });
      // Text is read when the field is left, not at every key.
      if (field.reloads && field.type !== "text") void read(send(next));
    },
    textDone(field: RequestInputField) {
      const changed = latest.current[field.id] !== readWith.current[field.id];
      if (field.reloads && changed) void read(send(latest.current));
    },
  };
}

/** Adds a rule, starting from the name and conditions of a common one if given. */
export function NewRequestRule({
  start,
  ...props
}: EditorProps & { start?: { name: string; conditions: RequestRouteConditions } }) {
  return <RuleEditor {...props} start={start} />;
}

/** Edits a rule, from how it is stored now. */
export function EditRequestRule({ id, ...props }: EditorProps & { id: string }) {
  const t = useT();
  const rule = useRequestRule(id);
  if (rule.data) {
    return (
      <RuleEditor
        {...props}
        rule={rule.data}
        reload={async () => {
          const { data, error } = await rule.refetch();
          if (error || !data) throw error ?? new Error();
          return data;
        }}
      />
    );
  }
  return (
    <>
      <DialogHeader>
        <DialogTitle>{t("web.admin.settings.requests.shared.edit")}</DialogTitle>
        <DialogDescription>
          {t("web.admin.settings.requests.rules.editorDescription")}
        </DialogDescription>
      </DialogHeader>
      {rule.isError ? (
        <p role="alert" className="text-destructive text-sm">
          {v2ErrorText(rule.error, t("web.admin.settings.requests.rules.loadFailed"))}
        </p>
      ) : (
        <FormSkeleton />
      )}
    </>
  );
}

function FormSkeleton() {
  return (
    <div className="space-y-2">
      <Skeleton className="h-9 w-full" />
      <Skeleton className="h-9 w-full" />
    </div>
  );
}

function RuleEditor({
  mediaType,
  plugin,
  lookups,
  names,
  onDone,
  rule,
  reload,
  start,
}: EditorProps & {
  rule?: RequestRule;
  reload?: () => Promise<RequestRule>;
  start?: { name: string; conditions: RequestRouteConditions };
}) {
  const t = useT();
  const type = mediaType.media_type;
  const source = rule ?? start;
  const [name, setName] = useState(source?.name ?? "");
  const [rows, setRows] = useState<ConditionRow[]>(() => conditionRows(source?.conditions ?? {}));
  const [etag, setETag] = useState(rule?.etag);
  const [conflict, setConflict] = useState(false);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [message, setMessage] = useState<string | null>(null);
  const what = useRuleForm(type, (rule?.values ?? {}) as RequestFormValues);
  const save = useSaveRequestRule();
  const nameId = useId();
  const changesId = useId();
  const changesRef = useRef<HTMLElement>(null);
  const focusField = useFocusRequestField(changesRef, save.isPending);
  // The form Save was pressed on while it was read again, such as by leaving a
  // text field for the button.
  const [pressedOn, setPressedOn] = useState<RequestSystemForm | null>(null);

  const conditions = rowsToConditions(rows);
  const fields = what.form ? visibleFields(what.form) : [];
  const unsupported = what.form ? hasUnknownRequiredField(what.form) : false;
  const drawn = new Set(fields.map((field) => VALUES + field.id));
  const fieldErrors = {
    ...what.problems,
    ...Object.fromEntries(
      Object.entries(errors)
        .filter(([key]) => drawn.has(key))
        .map(([key, text]) => [key.slice(VALUES.length), text]),
    ),
  };

  function touched(...keys: string[]) {
    setPressedOn(null);
    setMessage(null);
    setErrors((current) =>
      Object.fromEntries(
        Object.entries(current).filter(
          ([key]) => !keys.some((gone) => key === gone || key.startsWith(`${gone}.`)),
        ),
      ),
    );
  }

  function showErrors(next: Record<string, string>) {
    setErrors(next);
    const first = fields.find((field) => next[VALUES + field.id]);
    if (first) focusField(first.id);
  }

  async function reloadRule() {
    if (!reload) return;
    try {
      const fresh = await reload();
      setName(fresh.name);
      setRows(conditionRows(fresh.conditions));
      setETag(fresh.etag);
      what.restart(fresh.values as RequestFormValues);
      setConflict(false);
      setErrors({});
      setMessage(null);
    } catch (error) {
      setMessage(v2ErrorText(error, t("web.admin.settings.requests.shared.reloadFailed")));
    }
  }

  function submit() {
    if (!what.form || what.failure || unsupported) return;
    const missing = missingFields(what.form, what.values);
    if (missing.length > 0) {
      showErrors(
        Object.fromEntries(
          missing.map((field) => [
            VALUES + field.id,
            field.type === "text"
              ? t("web.requests.system.enterError")
              : t("web.requests.system.chooseError"),
          ]),
        ),
      );
      return;
    }
    setErrors({});
    setMessage(null);
    save.mutate(
      {
        rule: rule && etag ? { id: rule.id, etag } : undefined,
        mediaType: type,
        body: {
          // The server needs a name; a blank one saves as the description, in
          // English like every name the client makes up.
          name: name.trim() || autoRuleName(conditions, type, names, englishText),
          enabled: rule?.enabled ?? true,
          conditions,
          values: submittedValues(what.form, what.values),
        },
      },
      {
        onSuccess: (saved) => onDone(rule ? undefined : saved.id),
        onError: (error) => {
          if (isRequestEditorConflict(error)) setConflict(true);
          const validation = requestValidationErrors(error);
          if (!validation) return;
          showErrors(validation.fields);
          setMessage(validation.message);
        },
      },
    );
  }

  const submitWhenRead = useEffectEvent(() => {
    setPressedOn(null);
    // A form that asks something else now has to be seen first.
    if (pressedOn && what.form && sameQuestions(pressedOn, what.form)) submit();
  });
  useEffect(() => {
    if (pressedOn && !what.reading) submitWhenRead();
  }, [pressedOn, what.reading]);

  // Errors at a field that is drawn stay there; the rest go to the top.
  const unplaced = Object.fromEntries(Object.entries(errors).filter(([key]) => !drawn.has(key)));
  // A refusal of one field has that field's error as its message too.
  const summary = Object.values(fieldErrors).some((text) => text === message) ? null : message;

  return (
    <>
      <DialogHeader>
        <DialogTitle>
          {rule
            ? t("web.admin.settings.requests.ruleEditor.editTitle", { rule: rule.name })
            : t("web.admin.settings.requests.presets.title")}
        </DialogTitle>
        <DialogDescription>
          {t("web.admin.settings.requests.rules.editorDescription")}
        </DialogDescription>
      </DialogHeader>

      <EditorErrors message={summary} fieldErrors={unplaced} />

      <div className="space-y-1.5">
        <label htmlFor={nameId} className="block text-sm font-semibold">
          {t("web.admin.settings.requests.ruleEditor.name")}
        </label>
        <Input
          id={nameId}
          value={name}
          maxLength={100}
          onChange={(event) => {
            touched("name");
            setName(event.target.value);
          }}
          placeholder={autoRuleName(conditions, type, names)}
          aria-invalid={Boolean(errors.name)}
          aria-describedby={`${nameId}-hint`}
          className="sm:w-1/2"
        />
        <p id={`${nameId}-hint`} className="text-muted-foreground text-xs">
          {t("web.admin.settings.requests.ruleEditor.nameHint")}
        </p>
        <FieldError>{errors.name}</FieldError>
      </div>

      <RuleConditionsEditor
        mediaType={type}
        kinds={mediaType.conditions}
        rows={rows}
        onChange={(next) => {
          touched("conditions");
          setRows(next);
        }}
        lookups={lookups}
        errors={errors}
      />

      <section ref={changesRef} aria-labelledby={changesId} className="space-y-3">
        <h3 id={changesId} className="text-sm font-semibold">
          {t("web.admin.settings.requests.rules.changes")}
        </h3>
        {what.failure ? (
          <div role="alert" className="space-y-2 text-sm">
            <p className="text-destructive">
              {v2ErrorText(
                what.failure,
                t("web.admin.settings.requests.rules.formFailed", { plugin }),
              )}
            </p>
            <Button type="button" size="sm" variant="outline" onClick={what.readAgain}>
              {t("common.retry")}
            </Button>
          </div>
        ) : !what.form ? (
          <FormSkeleton />
        ) : (
          <RequestFormFields
            id={changesId}
            fields={fields}
            values={what.values}
            errors={fieldErrors}
            disabled={save.isPending}
            onChange={(field, value) => {
              touched("values");
              what.change(field, value);
            }}
            onTextDone={what.textDone}
          />
        )}
        {unsupported ? (
          <p role="alert" className="text-sm">
            {t("web.admin.settings.requests.rules.fieldUnsupported")}
          </p>
        ) : null}
      </section>

      {conflict ? <EditorConflict onReload={reloadRule} /> : null}

      <DialogFooter className="items-center gap-2">
        <p role="status" className="text-muted-foreground text-xs sm:me-auto">
          {what.reading && what.form ? t("web.requests.system.updatingForm") : null}
        </p>
        <Button type="button" variant="outline" onClick={() => onDone()}>
          {t("common.cancel")}
        </Button>
        <Button
          type="button"
          onClick={() => {
            if (what.reading) setPressedOn(what.form ?? null);
            else submit();
          }}
          disabled={save.isPending || conflict || !what.form || unsupported}
        >
          {save.isPending
            ? t("web.admin.settings.requests.shared.saving")
            : rule
              ? t("web.admin.settings.requests.ruleEditor.saveRule")
              : t("web.admin.settings.requests.shared.addRule")}
        </Button>
      </DialogFooter>
    </>
  );
}

/** A form-level error box: the problem's sentence and any error with no field to sit by. */
function EditorErrors({
  message,
  fieldErrors,
}: {
  message: string | null;
  fieldErrors: Record<string, string>;
}) {
  const unplaced = Object.entries(fieldErrors).filter(
    ([key]) => key !== "name" && key !== "conditions" && !key.startsWith("conditions."),
  );
  // A refusal with one field error carries that error as its message too; skip
  // the message when this box already shows the same text.
  const summary = message && !unplaced.some(([, detail]) => detail === message) ? message : null;
  if (!summary && unplaced.length === 0) return null;
  return (
    <div
      role="alert"
      className="border-destructive/40 bg-destructive/10 text-destructive-label space-y-1 rounded-md border px-3 py-2 text-sm"
    >
      {summary ? <p>{summary}</p> : null}
      {unplaced.map(([key, detail]) => (
        <p key={key}>{detail}</p>
      ))}
    </div>
  );
}
