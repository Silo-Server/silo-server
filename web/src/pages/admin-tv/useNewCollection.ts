import { useId, useState } from "react";

import {
  createAdminTvCollection,
  tvFieldErrors,
  type AdminTvCollection,
  type captureAdminTvAuthority,
} from "@/api/v2/adminTv";
import { useT } from "@/i18n";

import { tvCreateErrorText } from "./tvText";

/** What a new collection is asked for, and the write that makes it. */
export function useNewCollection() {
  const t = useT();
  const nameId = useId();
  const [name, setName] = useState("");
  // Everyone is the API's own default; the question is asked so it is a choice.
  const [everyone, setEveryone] = useState(true);
  const [error, setError] = useState("");

  /** The collection made, or undefined when it was not: the fields then say why. */
  async function create(
    authority?: ReturnType<typeof captureAdminTvAuthority>,
  ): Promise<AdminTvCollection | undefined> {
    const trimmed = name.trim();
    if (!trimmed) {
      setError(t("web.admin.tv.collections.nameRequired"));
      document.getElementById(nameId)?.focus();
      return undefined;
    }
    setError("");
    try {
      return await createAdminTvCollection({ name: trimmed, default_visible: everyone }, authority);
    } catch (err) {
      setError(tvFieldErrors(err).name ?? tvCreateErrorText(t, err, "collection"));
      return undefined;
    }
  }

  return { nameId, name, setName, everyone, setEveryone, error, setError, create };
}
