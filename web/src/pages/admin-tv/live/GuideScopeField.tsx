import { useId, useRef, useState } from "react";

import type { AdminTvSource } from "@/api/v2/adminTvLive";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useAdminTvSources } from "@/hooks/queries/admin/tv";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";

import { TvFieldError } from "../tvPresentation";
import { scopeIdsOf } from "./liveLogic";
import { counted, KIND_TEXT } from "./liveText";

/** A list longer than this can be searched. */
const FIND_ABOVE = 8;

/** A source just added, which the list of sources may not have yet. */
export type AddedSource = Pick<AdminTvSource, "id" | "kind" | "name">;

const TEXT = {
  all: ["web.admin.tv.live.guide.scope.all", "web.admin.tv.live.guide.scope.allHelp"],
  some: ["web.admin.tv.live.guide.scope.some", "web.admin.tv.live.guide.scope.someHelp"],
} as const;

/**
 * Which tuners and playlists a guide serves: every one, or those ticked here.
 * A source that is picked and no longer exists keeps a row, so that it can be
 * let go of.
 */
export function GuideScopeField({
  value,
  onChange,
  error,
  added,
  inputId,
}: {
  /** The ids of the sources served; null for all of them. */
  value: string[] | null;
  onChange: (next: string[] | null) => void;
  error?: string;
  /** The source the guide is offered for: listed first. */
  added?: AddedSource;
  /** The id of the “Only these sources” choice, for a refused save to go to. */
  inputId: string;
}) {
  const t = useT();
  const base = useId();
  const read = useAdminTvSources();
  const [typed, setTyped] = useState("");
  // What was ticked comes back when “All sources” was only tried.
  const ticked = useRef<string[]>([]);
  const errorId = `${base}-error`;

  const selected = new Set(value);
  const known: readonly AddedSource[] = read.data ?? [];
  const byName = known
    .filter((source) => source.id !== added?.id)
    .sort((a, b) => a.name.localeCompare(b.name, formatLocale(), { numeric: true }));
  const sources = added ? [added, ...byName] : byName;
  const listed = new Set(sources.map((source) => source.id));
  // Known to be gone only once the sources were read.
  const gone = read.data ? [...selected].filter((id) => !listed.has(id)) : [];
  const searchable = sources.length > FIND_ABOVE;
  const needle = searchable ? typed.trim().toLocaleLowerCase(formatLocale()) : "";
  const shown = sources.filter((source) =>
    source.name.toLocaleLowerCase(formatLocale()).includes(needle),
  );

  const row = (id: string, name: string, kind?: AdminTvSource["kind"]) => (
    <li key={id}>
      <label className="flex min-h-11 cursor-pointer items-center gap-3 px-3 py-2">
        <Checkbox
          checked={selected.has(id)}
          aria-labelledby={`${base}-${id}-name`}
          aria-describedby={kind ? `${base}-${id}-kind` : undefined}
          onCheckedChange={(checked) =>
            onChange(
              scopeIdsOf(
                checked === true ? [...selected, id] : [...selected].filter((one) => one !== id),
              ),
            )
          }
        />
        <span
          id={`${base}-${id}-name`}
          dir="auto"
          className="line-clamp-2 min-w-0 flex-1 text-sm wrap-anywhere"
          title={name}
        >
          {name}
        </span>
        {kind ? (
          <span id={`${base}-${id}-kind`} className="text-muted-foreground shrink-0 text-xs">
            {id === added?.id ? (
              <Badge variant="secondary">{t("web.admin.tv.live.guide.scope.added")}</Badge>
            ) : (
              t(KIND_TEXT[kind])
            )}
          </span>
        ) : null}
      </label>
    </li>
  );

  return (
    <fieldset className="min-w-0 space-y-3">
      <legend className="text-sm leading-none font-medium">
        {t("web.admin.tv.live.guide.scope.legend")}
      </legend>
      {(["all", "some"] as const).map((option) => (
        <label key={option} className="flex max-w-xl items-start gap-2.5 text-sm">
          <input
            id={option === "some" ? inputId : undefined}
            type="radio"
            name={`${base}-scope`}
            className="accent-primary mt-0.5 size-4 shrink-0"
            checked={(value === null) === (option === "all")}
            // Named by its label alone; the sentence under it is its description.
            aria-labelledby={`${base}-${option}-label`}
            aria-describedby={
              option === "some" && error
                ? `${errorId} ${base}-${option}-help`
                : `${base}-${option}-help`
            }
            onChange={() => {
              if (value) ticked.current = value;
              setTyped("");
              onChange(option === "all" ? null : ticked.current);
            }}
          />
          <span className="min-w-0">
            <span id={`${base}-${option}-label`} className="font-medium">
              {t(TEXT[option][0])}
            </span>
            <span id={`${base}-${option}-help`} className="text-muted-foreground block text-xs">
              {t(TEXT[option][1])}
            </span>
          </span>
        </label>
      ))}
      {/* Over the list: under it, a long one would leave it out of view. */}
      {error ? (
        <div className="sm:ps-6.5">
          <TvFieldError id={errorId}>{error}</TvFieldError>
        </div>
      ) : null}
      {value ? (
        <div className="max-w-xl space-y-2 sm:ps-6.5">
          {searchable ? (
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
              <Label htmlFor={`${base}-find`} className="sr-only">
                {t("web.admin.tv.live.guide.scope.find")}
              </Label>
              <Input
                id={`${base}-find`}
                type="search"
                autoComplete="off"
                className="min-w-40 flex-1"
                value={typed}
                placeholder={t("web.admin.tv.live.guide.scope.find")}
                onChange={(event) => setTyped(event.target.value)}
                // Enter searches; it does not submit the form around it.
                onKeyDown={(event) => {
                  if (event.key === "Enter") event.preventDefault();
                }}
              />
              {/* What is ticked can be outside the search, or scrolled away. */}
              <span role="status" className="text-muted-foreground text-xs">
                {t("web.admin.tv.live.guide.scope.chosen", counted(value.length))}
              </span>
            </div>
          ) : null}
          <div
            role="group"
            aria-labelledby={`${base}-some-label`}
            className="border-border/70 max-h-72 overflow-y-auto overscroll-contain rounded-lg border"
          >
            {read.isError && !read.data ? (
              <div role="alert" className="flex flex-wrap items-center gap-2 p-3 text-sm">
                {t("web.admin.tv.live.sources.loadFailed")}
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  onClick={() => void read.refetch()}
                >
                  {t("common.retry")}
                </Button>
              </div>
            ) : read.isPending ? (
              <p role="status" className="text-muted-foreground p-3 text-sm">
                {t("common.loading")}
              </p>
            ) : null}
            {shown.length + gone.length > 0 ? (
              <ul className="divide-border/70 divide-y">
                {gone.map((id) => row(id, t("web.admin.tv.live.guide.scope.gone")))}
                {shown.map((source) => row(source.id, source.name, source.kind))}
              </ul>
            ) : read.data ? (
              <p role="status" className="text-muted-foreground p-3 text-sm">
                {t(
                  needle
                    ? "web.admin.tv.live.guide.scope.noMatch"
                    : "web.admin.tv.live.sources.empty.title",
                )}
              </p>
            ) : null}
          </div>
        </div>
      ) : null}
    </fieldset>
  );
}
