import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useRef, useState, type ReactNode, type RefObject } from "react";
import { toast } from "sonner";
import type { RequestSystemForm } from "@/api/requestSystem";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { RequestActionDialog } from "@/components/requests/RequestActionDialog";
import { useResolveRequestSystem } from "@/hooks/queries/useRequestSystem";
import { invalidateRequestSurfaces } from "@/hooks/queries/useRequests";
import { useT } from "@/i18n";
import {
  RequestActionSender,
  requestTargetKey,
  type RequestActionOutcome,
  type RequestActionTarget,
} from "@/lib/requestActions";
import {
  initialValues,
  needsPerson,
  submittedValues,
  type RequestFormValues,
} from "@/lib/requestForm";
import { actionText } from "@/lib/requestSystem";

type CreateTarget = Extract<RequestActionTarget, { type: "create" }>;
type RecordTarget = Extract<RequestActionTarget, { type: "record" }>;

export interface RequestActionControls {
  /** Starts an action of a request run by a plugin, or a new request for a title. */
  start: (target: RequestActionTarget) => void;
  /**
   * Requests a title with whichever system runs requests: the plugin's form
   * when one does, else `builtIn`. Safe to call before the status is known.
   */
  request: (target: CreateTarget, builtIn: () => void) => void;
  /** Whether this target waits for an answer outside the dialog. */
  isPending: (target: RequestActionTarget) => boolean;
  /** Some action does; the others wait for it. */
  isBusy: boolean;
  /** Render it once, next to the buttons that start actions. */
  dialog: ReactNode;
}

/** The control that has focus. For a menu's item, the button of the menu, which outlives it. */
function focusOrigin(): HTMLElement | null {
  const focused = document.activeElement;
  if (!(focused instanceof HTMLElement)) return null;
  const menu = focused.closest('[role="menu"]');
  const button = menu?.id
    ? document.querySelector<HTMLElement>(`[aria-controls="${CSS.escape(menu.id)}"]`)
    : null;
  return button ?? focused;
}

/**
 * Carries out actions of a request plugin: asks what an action needs, shows
 * the form or the question that goes with it, sends it, and says what came of
 * it. An action that needs nothing is sent straight away.
 */
export function useRequestAction({
  focusFallback,
}: {
  /** Gets focus after a dialog when what opened it is gone, such as a row that left its list. */
  focusFallback?: RefObject<HTMLElement | null>;
} = {}): RequestActionControls {
  const t = useT();
  const queryClient = useQueryClient();
  const resolveSystem = useResolveRequestSystem();
  const [sender] = useState(() => new RequestActionSender());
  const [pendingKey, setPendingKey] = useState<string | null>(null);
  const busy = useRef(false);
  const [form, setForm] = useState<{
    target: RequestActionTarget;
    form: RequestSystemForm;
    key: number;
  } | null>(null);
  // The key of the form on screen. An older one can still get its answer.
  const [openForm, setOpenForm] = useState<number | null>(null);
  const [question, setQuestion] = useState<RecordTarget | null>(null);
  const [questionOpen, setQuestionOpen] = useState(false);
  // What had focus when the action started. No dialog here has a trigger of
  // its own for Radix to go back to.
  const opener = useRef<HTMLElement | null>(null);

  const returnFocus = (event: Event) => {
    event.preventDefault();
    if (opener.current?.isConnected) opener.current.focus();
    else focusFallback?.current?.focus({ preventScroll: true });
  };

  const preview = useCallback(
    async (target: RequestActionTarget, values: RequestFormValues = {}, signal?: AbortSignal) => {
      const outcome = await sender.preview(target, values, signal);
      // What is on screen offered something that can't be done any more.
      if (outcome.type === "stale" || outcome.type === "refused") {
        invalidateRequestSurfaces(queryClient);
      }
      return outcome;
    },
    [sender, queryClient],
  );

  const submit = useCallback(
    async (target: RequestActionTarget, values: RequestFormValues = {}) => {
      const outcome = await sender.submit(target, values);
      // Refused and failed actions too: someone else may have acted first, or
      // the answer got lost after the action went through.
      if (outcome.type !== "form" && outcome.type !== "invalid") {
        invalidateRequestSurfaces(queryClient);
      }
      return outcome;
    },
    [sender, queryClient],
  );

  const lastKey = useRef(0);
  const showForm = useCallback((target: RequestActionTarget, next: RequestSystemForm) => {
    const key = ++lastKey.current;
    setForm({ target, form: next, key });
    setOpenForm(key);
  }, []);

  /** Says what came of an action. Outside a dialog that is a toast. */
  const report = useCallback(
    (target: RequestActionTarget, outcome: RequestActionOutcome) => {
      switch (outcome.type) {
        case "form":
          showForm(target, outcome.form);
          return;
        case "done":
          toast.success(
            outcome.message ??
              t(
                target.type === "create"
                  ? "web.common.requests.toast.submitted"
                  : "web.requests.system.updated",
              ),
          );
          return;
        case "invalid":
          toast.error(Object.values(outcome.errors)[0] ?? t("web.requests.system.actionFailed"));
          return;
        case "stale":
          toast.info(t("web.requests.system.recordChanged"));
          return;
        default:
          toast.error(outcome.message);
      }
    },
    [showForm, t],
  );

  /** Runs one action at a time, so a double click sends one request. */
  const run = useCallback(async (key: string, work: () => Promise<void>) => {
    if (busy.current) return;
    busy.current = true;
    opener.current = focusOrigin();
    setPendingKey(key);
    try {
      await work();
    } finally {
      busy.current = false;
      setPendingKey(null);
    }
  }, []);

  const begin = useCallback(
    async (target: RequestActionTarget) => {
      const action = target.type === "record" ? target.action : undefined;
      if (action && !action.needs_input) {
        if (action.confirm_text) {
          setQuestion(target as RecordTarget);
          setQuestionOpen(true);
          return;
        }
        report(target, await submit(target));
        return;
      }
      const outcome = await preview(target);
      // A new request with nothing to read or choose is one click. An action
      // that asks for input always shows what it asks.
      if (outcome.type === "form" && !action && !needsPerson(outcome.form)) {
        const values = submittedValues(outcome.form, initialValues(outcome.form));
        report(target, await submit(target, values));
        return;
      }
      report(target, outcome);
    },
    [preview, report, submit],
  );

  const start = useCallback(
    (target: RequestActionTarget) => {
      void run(requestTargetKey(target), () => begin(target));
    },
    [begin, run],
  );

  const request = useCallback(
    (target: CreateTarget, builtIn: () => void) => {
      void run(requestTargetKey(target), async () => {
        if (await resolveSystem()) await begin(target);
        else builtIn();
      });
    },
    [begin, resolveSystem, run],
  );

  const isPending = useCallback(
    (target: RequestActionTarget) => pendingKey === requestTargetKey(target),
    [pendingKey],
  );

  const dialog = (
    <>
      {form ? (
        <RequestActionDialog
          key={form.key}
          target={form.target}
          form={form.form}
          open={openForm === form.key}
          onClose={() => setOpenForm(null)}
          onCloseAutoFocus={returnFocus}
          preview={(values, signal) => preview(form.target, values, signal)}
          submit={(values) => submit(form.target, values)}
          onSettled={(outcome) => {
            setOpenForm((shown) => (shown === form.key ? null : shown));
            report(form.target, outcome);
          }}
        />
      ) : null}
      {question ? (
        <ConfirmDialog
          open={questionOpen}
          onOpenChange={setQuestionOpen}
          title={actionText(t, question.action)}
          description={question.action.confirm_text}
          confirmLabel={actionText(t, question.action)}
          variant={question.action.style === "danger" ? "destructive" : "default"}
          onConfirm={() => {
            const from = opener.current;
            void run(requestTargetKey(question), async () => {
              // The confirm button had focus; go back to the one before it.
              opener.current = from;
              report(question, await submit(question));
            });
          }}
          onCloseAutoFocus={returnFocus}
        />
      ) : null}
    </>
  );

  return { start, request, isPending, isBusy: pendingKey !== null, dialog };
}
