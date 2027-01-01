import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { Loader2 } from "lucide-react";
import type { RequestSystemForm } from "@/api/requestSystem";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { useT } from "@/i18n";
import type { RequestActionOutcome, RequestActionTarget } from "@/lib/requestActions";
import {
  hasUnknownRequiredField,
  initialValues,
  missingFields,
  submittedValues,
  visibleFields,
  type RequestFieldValue,
  type RequestFormValues,
  type RequestInputField,
} from "@/lib/requestForm";
import { actionText } from "@/lib/requestSystem";
import { REQUEST_FIELD_ATTRIBUTE, RequestFormFields } from "./RequestFormFields";

export interface RequestActionDialogProps {
  target: RequestActionTarget;
  /** The form the request system answered with. */
  form: RequestSystemForm;
  open: boolean;
  onClose: () => void;
  onCloseAutoFocus: (event: Event) => void;
  preview: (values: RequestFormValues, signal: AbortSignal) => Promise<RequestActionOutcome>;
  submit: (values: RequestFormValues) => Promise<RequestActionOutcome>;
  /** The action is over: it was carried out, or its request has changed. */
  onSettled: (outcome: RequestActionOutcome) => void;
}

/** Whether two readings of a form ask the same, whatever they suggest as answers. */
function sameQuestions(before: RequestSystemForm, after: RequestSystemForm): boolean {
  const questions = (form: RequestSystemForm) =>
    JSON.stringify(form.fields.map(({ default: _suggested, ...question }) => question));
  return questions(before) === questions(after);
}

interface Notice {
  tone: "error" | "info";
  text: string;
}

/**
 * The form a request plugin asks a person to fill in before it does something.
 * A choice that changes the form has it read again, with the values kept where
 * the new form still offers them.
 */
export function RequestActionDialog({
  target,
  form: firstForm,
  open,
  onClose,
  onCloseAutoFocus,
  preview,
  submit,
  onSettled,
}: RequestActionDialogProps) {
  const t = useT();
  const id = useId();
  const formRef = useRef<HTMLFormElement>(null);
  const [form, setForm] = useState(firstForm);
  const [values, setValues] = useState(() => initialValues(firstForm));
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [notice, setNotice] = useState<Notice | null>(null);
  const [busy, setBusy] = useState<"form" | "submit" | null>(null);
  // The read of the form under way; a newer one replaces it.
  const reading = useRef<AbortController | null>(null);
  // The text a field had when the form was last read, to skip a read that changes nothing.
  const readWith = useRef<RequestFormValues>(values);
  // Submit was pressed while the form was read, such as by leaving a text field for it.
  const sendWhenRead = useRef(false);
  useEffect(() => () => reading.current?.abort(), []);
  const latestValues = useRef(values);
  useEffect(() => {
    latestValues.current = values;
  }, [values]);
  const isOpen = useRef(open);
  useEffect(() => {
    isOpen.current = open;
    if (!open) reading.current?.abort();
  }, [open]);

  const action = target.type === "record" ? target.action : undefined;
  const fields = visibleFields(form);
  const cannotFinish = hasUnknownRequiredField(form);

  /** Shows errors at their fields, and those of fields that are not drawn above them. */
  function showErrors(next: Record<string, string>) {
    const drawn = new Set(fields.map((field) => field.id));
    const elsewhere = Object.entries(next)
      .filter(([field]) => !drawn.has(field))
      .map(([, text]) => text);
    setErrors(next);
    setNotice(elsewhere.length > 0 ? { tone: "error", text: elsewhere.join(" ") } : null);
    const first = fields.find((field) => next[field.id]);
    if (!first) return;
    // After the errors are drawn, so a screen reader reads the field with its error.
    requestAnimationFrame(() => {
      const box = [
        ...(formRef.current?.querySelectorAll(`[${REQUEST_FIELD_ATTRIBUTE}]`) ?? []),
      ].find((one) => one.getAttribute(REQUEST_FIELD_ATTRIBUTE) === first.id);
      box?.querySelector<HTMLElement>("button:not(:disabled), textarea")?.focus();
    });
  }

  async function readAgain(current: RequestFormValues, because?: Notice) {
    reading.current?.abort();
    const controller = new AbortController();
    reading.current = controller;
    readWith.current = current;
    setBusy("form");
    setNotice(because ?? null);
    const outcome = await preview(submittedValues(form, current), controller.signal);
    if (controller.signal.aborted) return;
    reading.current = null;
    setBusy(null);
    const send = sendWhenRead.current;
    sendWhenRead.current = false;
    switch (outcome.type) {
      case "form": {
        // What the person changed while the form was read counts too.
        const kept = initialValues(outcome.form, latestValues.current);
        // The form does not know of it yet: leaving that field reads it again.
        readWith.current = initialValues(outcome.form, current);
        setForm(outcome.form);
        setValues(kept);
        setErrors({});
        // A form that asks something else now has to be seen first.
        if (send && sameQuestions(form, outcome.form)) void sendValues(outcome.form, kept);
        return;
      }
      case "invalid":
        showErrors(outcome.errors);
        return;
      case "refused":
      case "failed":
        setNotice({ tone: "error", text: outcome.message });
        return;
      default:
        onSettled(outcome);
    }
  }

  function change(field: RequestInputField, value: RequestFieldValue) {
    const next = { ...values, [field.id]: value };
    sendWhenRead.current = false;
    setValues(next);
    setNotice(null);
    setErrors(({ [field.id]: _fixed, ...others }) => others);
    // Text is read when the field is left, not at every key.
    if (field.reloads && field.type !== "text") void readAgain(next);
  }

  function textDone(field: RequestInputField) {
    if (field.reloads && values[field.id] !== readWith.current[field.id]) void readAgain(values);
  }

  function send(event: FormEvent) {
    event.preventDefault();
    if (cannotFinish || busy === "submit") return;
    if (busy === "form") sendWhenRead.current = true;
    else void sendValues(form, values);
  }

  async function sendValues(form: RequestSystemForm, values: RequestFormValues) {
    const missing = missingFields(form, values);
    if (missing.length > 0) {
      showErrors(
        Object.fromEntries(
          missing.map((field) => [
            field.id,
            field.type === "text"
              ? t("web.requests.system.enterError")
              : t("web.requests.system.chooseError"),
          ]),
        ),
      );
      return;
    }
    setBusy("submit");
    setNotice(null);
    setErrors({});
    const outcome = await submit(submittedValues(form, values));
    setBusy(null);
    if (!isOpen.current) {
      // Closed meanwhile: a toast says what came of it, unless it asks for more.
      if (outcome.type !== "form") onSettled(outcome);
      return;
    }
    switch (outcome.type) {
      case "form":
        setForm(outcome.form);
        setValues((now) => initialValues(outcome.form, now));
        return;
      case "invalid":
        showErrors(outcome.errors);
        return;
      case "refused":
      case "failed":
        setNotice({ tone: "error", text: outcome.message });
        return;
      case "stale":
        // A new request has no version of its own to read again, only its form.
        if (target.type === "create") {
          void readAgain(values, { tone: "info", text: t("web.requests.system.formOutdated") });
          return;
        }
    }
    onSettled(outcome);
  }

  const actionLabel = action ? actionText(t, action) : t("web.requests.request");
  const heading = form.title || actionLabel;
  const title = target.type === "create" ? target.title : target.record.title;
  // Most plugins name the title in the heading already.
  const description = action?.confirm_text || (heading?.includes(title) ? undefined : title);

  return (
    <Dialog open={open} onOpenChange={(next) => !next && onClose()}>
      <DialogContent
        className="sm:max-w-md"
        onCloseAutoFocus={onCloseAutoFocus}
        {...(!description && { "aria-describedby": undefined })}
      >
        <DialogHeader>
          <DialogTitle dir="auto">{heading}</DialogTitle>
          {description ? <DialogDescription dir="auto">{description}</DialogDescription> : null}
        </DialogHeader>
        <form ref={formRef} noValidate onSubmit={send} className="grid gap-5">
          {notice ? (
            <p
              role={notice.tone === "error" ? "alert" : "status"}
              dir="auto"
              className={
                notice.tone === "error"
                  ? "text-destructive text-sm font-medium wrap-anywhere"
                  : "text-sm wrap-anywhere"
              }
            >
              {notice.text}
            </p>
          ) : null}
          <RequestFormFields
            id={id}
            fields={fields}
            values={values}
            errors={errors}
            disabled={busy === "submit"}
            onChange={change}
            onTextDone={textDone}
          />
          {cannotFinish ? (
            <p role="alert" className="text-sm">
              {t("web.requests.system.cannotFinish")}
            </p>
          ) : null}
          <DialogFooter className="items-center">
            <p role="status" className="text-muted-foreground text-xs sm:me-auto">
              {busy === "form" ? t("web.requests.system.updatingForm") : null}
            </p>
            <Button type="button" variant="outline" onClick={onClose} className="max-sm:w-full">
              {t("common.cancel")}
            </Button>
            <Button
              type="submit"
              variant={action?.style === "danger" ? "destructive" : "default"}
              disabled={busy === "submit" || cannotFinish}
              className="h-auto min-h-9 whitespace-normal max-sm:w-full"
            >
              {busy === "submit" ? (
                <Loader2 className="size-4 animate-spin" aria-hidden="true" />
              ) : null}
              <span dir="auto" className="wrap-anywhere">
                {form.submit_label || actionLabel}
              </span>
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
