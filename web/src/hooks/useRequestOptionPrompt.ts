import {
  requestChoiceKey,
  requestChoices,
  requestOptionsToSend,
  type RequestChoiceKey,
  type RequestOptionPicks,
} from "@/lib/requestOptions";
import { useEffect, useRef, useState } from "react";
import { toast } from "sonner";
import { captureProfileRequestContext, isCapturedProfileAuthorityActive } from "@/api/client";
import type { RequestOptionOffer, RequestOptionsToSend } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { t } from "@/i18n";

export type RequestAction = "defaults" | "version" | "settings";

interface Intent {
  action?: RequestAction;
  edit?: boolean;
  title: string;
  load: (signal: AbortSignal) => Promise<RequestOptionOffer>;
  send: (chosen?: RequestOptionsToSend) => Promise<unknown>;
}

export interface RequestOptionPrompt {
  edit?: boolean;
  chooseVersion?: boolean;
  title: string;
  offer: RequestOptionOffer;
  stale: boolean;
  submit: (chosen?: RequestOptionsToSend) => Promise<void>;
}

export function optionsChanged(error: unknown) {
  return (
    error instanceof V2ProblemError &&
    error.problemType === "validation_failed" &&
    error.problem.errors?.some(
      ({ location }) =>
        location === "body.intent" ||
        location === "body.result_intent" ||
        location?.startsWith("body.result_intent.") ||
        location === "body.options_offer" ||
        location === "body.options",
    )
  );
}

/** A click can open a settings form or submit immediately. A refreshed offer
 * after a validation failure must never submit on its own. */
export function useRequestOptionPrompt() {
  const active = useRef<AbortController | null>(null);
  const [prompt, setPrompt] = useState<RequestOptionPrompt | null>(null);
  const [busy, setBusy] = useState(false);
  useEffect(() => () => active.current?.abort(), []);

  function close() {
    active.current?.abort();
    active.current = null;
    setPrompt(null);
    setBusy(false);
  }

  async function start(intent: Intent) {
    if (active.current) return;
    const controller = new AbortController();
    active.current = controller;
    const context = captureProfileRequestContext();
    function current() {
      if (controller.signal.aborted) return false;
      if (context && !isCapturedProfileAuthorityActive(context)) {
        close();
        return false;
      }
      return true;
    }

    // Once a viewer has been asked for an exact version, a later refresh
    // must not switch them back to an automatic order.
    let chooseVersion = intent.action === "version";
    async function read(stale: boolean) {
      setBusy(true);
      let offer: RequestOptionOffer;
      try {
        offer = await intent.load(controller.signal);
      } catch {
        if (current()) {
          toast.error(t("web.requests.options.failure"));
          close();
        }
        return;
      }
      if (!current()) return;
      // Cards without a separate version menu need to expose the provider's
      // choices here. The title's explicit defaults action stays automatic.
      const showResults = !intent.action && !intent.edit && offer.result_offers?.length;
      if (offer.automatic_unavailable || showResults) chooseVersion = true;
      if (
        (intent.edit || (intent.action === "settings" && !chooseVersion)) &&
        !offer.options.length
      ) {
        toast.info(t("web.requests.options.none"));
        close();
        return;
      }
      if (
        !chooseVersion &&
        !offer.requested_version &&
        !offer.result_labels?.length &&
        !stale &&
        (intent.action === "defaults" ||
          (!intent.edit &&
            !intent.action &&
            offer.options.every((option) => option.single_profile))) &&
        !offer.saved?.length &&
        !offer.review_required &&
        !offer.requester_reselection_required
      ) {
        const defaults = requestOptionsToSend(offer, {});
        if (defaults !== null) return submit(defaults, true);
      }
      setPrompt({
        edit: intent.edit,
        chooseVersion,
        title: intent.title,
        offer,
        stale,
        submit,
      });
      setBusy(false);
    }

    let submitting = false;
    async function submit(chosen?: RequestOptionsToSend, immediate = false): Promise<void> {
      if (submitting || !current()) return;
      submitting = true;
      setBusy(true);
      try {
        await intent.send(chosen);
        if (current()) close();
      } catch (error) {
        // The mutation already reports the failure. Keep the dialog open
        // for transient errors, preserving choices that are still valid.
        if (!current()) return;
        if (optionsChanged(error)) await read(true);
        else if (immediate) close();
        else setBusy(false);
      } finally {
        submitting = false;
      }
    }
    await read(false);
  }

  return { start, prompt, busy, close };
}

/** No labels or IDs from an old offer can choose a value in a new one. */
export function useRequestPicks(
  source?: RequestOptionOffer,
  stale = false,
  chooseVersion = false,
  initialVersion?: RequestChoiceKey,
) {
  const [selected, setSelected] = useState<{ source: RequestOptionOffer; version: string }>();
  const versions = chooseVersion ? requestChoices(source) : undefined;
  // Only the requested version travels from the dropdown to the season
  // picker. Its token and settings must come from the current season scope.
  const selection =
    initialVersion && !stale
      ? (selected?.version ?? initialVersion)
      : selected?.source === source
        ? selected?.version
        : undefined;
  const version = versions?.find((v) => requestChoiceKey(v) === selection);
  const offer = chooseVersion ? version : source;
  const [picked, setPicked] = useState<{
    offer?: RequestOptionOffer;
    values: RequestOptionPicks;
  }>();
  const values = picked?.offer === offer && picked ? picked.values : {};
  const picks: RequestOptionPicks = {};
  for (const option of offer?.options ?? []) {
    picks[option.key] =
      values[option.key] ?? (stale && !option.single_profile ? "" : (option.default ?? ""));
  }
  const settings = requestOptionsToSend(offer, picks);
  let chosen = settings;
  if (chooseVersion) {
    if (!version?.offer || !settings) chosen = null;
    else if ("id" in version)
      chosen = { ...settings, result_intent: { id: version.id, offer: version.offer } };
    else
      chosen = {
        ...settings,
        intent: { version: 1, selection: version.version, offer: version.offer },
      };
  } else if (source?.requester_reselection_required || (stale && !offer?.offer)) {
    chosen = null;
  }
  return {
    chosen,
    reset: () => {
      setPicked(undefined);
      setSelected(undefined);
    },
    fields: {
      offer,
      automaticUnavailable: !source?.upgrade && source?.automatic_unavailable,
      versions,
      version,
      onVersion: (value: string) => {
        if (source) setSelected({ source, version: value });
        setPicked(undefined);
      },
      stale,
      picks,
      onPick: (key: string, value: string) =>
        setPicked({ offer, values: { ...picks, [key]: value } }),
    },
  };
}
