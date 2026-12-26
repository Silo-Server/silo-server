import { CircleAlert } from "lucide-react";
import { useId } from "react";

import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Textarea } from "@/components/ui/textarea";
import { useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { numberText, useT } from "@/i18n";
import { pathInText } from "@/lib/pathInText";
import { cn } from "@/lib/utils";

import { TvFieldError } from "../tvPresentation";
import { StoredOrigin } from "./StoredAddress";
import { emptyAddress, type AddressDraft, type AddressProblem } from "./liveLogic";

// Examples shown in the empty fields; they are the same in every language.
const FILE_EXAMPLE = { playlist: "lists/home.m3u", guide: "lists/guide.xml" };
const WEB_EXAMPLE = "https://";
/** Each form names the one format it reads. */
const HELP = {
  playlist: {
    web: "web.admin.tv.live.address.webHelpPlaylist",
    file: "web.admin.tv.live.address.fileHelpPlaylist",
    fileIn: "web.admin.tv.live.address.fileHelpInPlaylist",
  },
  guide: {
    web: "web.admin.tv.live.address.webHelpGuide",
    file: "web.admin.tv.live.address.fileHelpGuide",
    fileIn: "web.admin.tv.live.address.fileHelpInGuide",
  },
} as const;
const HEADER_EXAMPLE = "User-Agent: Example/1.0";

/**
 * Where a source or a guide source is read from: a web address, or a file in
 * the server's import folder. There is no upload: the file is put in that
 * folder on the server.
 *
 * Of a stored web address only `origin` is shown, with dots for the rest, which
 * can hold account details. With `stored`, the field offers to replace it;
 * replacing it replaces its request headers and its private-network switch
 * with it.
 */
export function AddressField({
  value,
  onChange,
  stored,
  origin,
  file,
  files = true,
  problem,
  refusal,
  warning,
  what,
  disabled,
  inputId,
}: {
  value: AddressDraft;
  onChange: (next: AddressDraft) => void;
  /** An address is already stored for this source. */
  stored: boolean;
  /** Where the stored address is: its scheme, host and port. Absent for a file. */
  origin?: string;
  /** The file it is read from, by its path in the import folder. Absent for a web address. */
  file?: string;
  /** Whether a file in the import folder can be named; a tuner takes an address only. */
  files?: boolean;
  problem?: AddressProblem | null;
  /** The server's refusal of the address. */
  refusal?: string;
  /** Worth a look, and no reason to stop: such as an address added before. */
  warning?: string;
  /** What the address is of, for the labels: a playlist source, a guide file, a tuner. */
  what: "playlist" | "guide" | "tuner";
  disabled?: boolean;
  inputId: string;
}) {
  const t = useT();
  // A tuner has an address of its own kind and no file, so it uses neither.
  const kind = what === "guide" ? "guide" : "playlist";
  const name = useId();
  const errorId = useId();
  const privateId = useId();
  const headersId = useId();
  const settings = useAdminTvSettings().data?.value;
  const importDir = settings?.import_dir;
  const headerLine = typeof problem === "object" && problem !== null ? problem.headerLine : null;
  const addressError =
    problem === "empty"
      ? t(
          value.mode === "file"
            ? "web.admin.tv.live.address.fileRequired"
            : "web.admin.tv.live.address.required",
        )
      : problem === "notWeb"
        ? t("web.admin.tv.live.address.notWeb")
        : problem === "malformed"
          ? t("web.admin.tv.live.address.malformed")
          : problem === "userInfo"
            ? t("web.admin.tv.live.address.userInfo")
            : problem === "filePath"
              ? t("web.admin.tv.live.address.filePath")
              : undefined;

  if (value.mode === "keep")
    return (
      <div className="space-y-1.5">
        <span className="text-sm leading-none font-medium">
          {t("web.admin.tv.live.address.label")}
        </span>
        <div className="flex flex-wrap items-center gap-3">
          <p className="text-muted-foreground text-sm">
            {file ? (
              t("web.admin.tv.live.address.isFile", { file: pathInText(file) })
            ) : stored && origin ? (
              <span className="text-foreground">
                <StoredOrigin origin={origin} tuner={what === "tuner"} />
              </span>
            ) : (
              t(
                !stored
                  ? "web.admin.tv.live.address.notSet"
                  : files
                    ? "web.admin.tv.live.address.isSetEither"
                    : "web.admin.tv.live.address.isSet",
              )
            )}
          </p>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={disabled}
            onClick={() => onChange(emptyAddress("url"))}
          >
            {stored ? t("web.admin.tv.live.address.replace") : t("web.admin.tv.live.address.set")}
          </Button>
        </div>
        <p className="text-muted-foreground text-xs">{t("web.admin.tv.live.address.writeOnly")}</p>
      </div>
    );

  return (
    <fieldset disabled={disabled} className="min-w-0 space-y-3">
      <legend className="text-sm leading-none font-medium">
        {stored ? t("web.admin.tv.live.address.newLabel") : t("web.admin.tv.live.address.label")}
      </legend>
      {files ? (
        <div className="flex flex-wrap gap-2">
          {(["url", "file"] as const).map((mode) => (
            <label
              key={mode}
              className={cn(
                "border-border has-focus-visible:ring-ring/60 cursor-pointer rounded-lg border px-3 py-2 text-sm has-focus-visible:ring-2",
                value.mode === mode
                  ? "border-foreground bg-accent font-medium"
                  : "hover:bg-surface-hover",
              )}
            >
              <input
                type="radio"
                name={name}
                className="sr-only"
                checked={value.mode === mode}
                onChange={() => onChange({ ...value, mode, value: "" })}
              />
              {t(
                mode === "url"
                  ? "web.admin.tv.live.address.byWeb"
                  : "web.admin.tv.live.address.byFile",
              )}
            </label>
          ))}
        </div>
      ) : null}
      <div className="space-y-1.5">
        <Label htmlFor={inputId}>
          {value.mode === "file"
            ? t("web.admin.tv.live.address.fileName")
            : what === "tuner"
              ? t("web.admin.tv.live.address.tunerAddress")
              : t("web.admin.tv.live.address.webAddress")}
        </Label>
        <Input
          id={inputId}
          dir="ltr"
          type={value.mode === "file" ? "text" : "url"}
          inputMode={value.mode === "file" ? "text" : "url"}
          autoComplete="off"
          spellCheck={false}
          value={value.value}
          placeholder={value.mode === "file" ? FILE_EXAMPLE[kind] : WEB_EXAMPLE}
          className="max-w-xl"
          aria-invalid={addressError || refusal ? true : undefined}
          aria-describedby={addressError || refusal ? errorId : undefined}
          onChange={(event) => onChange({ ...value, value: event.target.value })}
        />
        <TvFieldError id={errorId}>{addressError ?? refusal}</TvFieldError>
        <div role="status">
          {warning ? (
            <p className="text-warning-label flex items-start gap-2 text-sm">
              <CircleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              {warning}
            </p>
          ) : null}
        </div>
        <p className="text-muted-foreground text-xs">
          {value.mode === "file"
            ? importDir
              ? t(HELP[kind].fileIn, { folder: pathInText(importDir) })
              : t(
                  // Settings that name no folder are of a server without one.
                  settings ? "web.admin.tv.live.address.noFolder" : HELP[kind].file,
                )
            : what === "tuner"
              ? t("web.admin.tv.live.address.tunerHelp")
              : t(HELP[kind].web)}
        </p>
      </div>
      {what === "playlist" || (what === "guide" && value.mode === "url") ? (
        <>
          <div className="flex items-start gap-2.5">
            <Checkbox
              id={privateId}
              className="mt-0.5"
              checked={value.allowPrivate}
              aria-describedby={`${privateId}-help`}
              onCheckedChange={(checked) => onChange({ ...value, allowPrivate: checked === true })}
            />
            <div className="min-w-0 space-y-1">
              <Label htmlFor={privateId}>{t("web.admin.tv.live.address.allowPrivate")}</Label>
              <p id={`${privateId}-help`} className="text-muted-foreground text-xs">
                {t("web.admin.tv.live.address.allowPrivateHelp")}
              </p>
            </div>
          </div>
          {value.mode === "url" ? (
            <div className="space-y-1.5">
              <Label htmlFor={headersId}>{t("web.admin.tv.live.address.headers")}</Label>
              <Textarea
                id={headersId}
                dir="ltr"
                rows={2}
                spellCheck={false}
                value={value.headers}
                placeholder={HEADER_EXAMPLE}
                className="max-w-xl font-mono text-xs"
                aria-invalid={headerLine ? true : undefined}
                aria-describedby={`${headersId}-help`}
                onChange={(event) => onChange({ ...value, headers: event.target.value })}
              />
              {headerLine ? (
                <p role="alert" className="text-destructive text-xs">
                  {t("web.admin.tv.live.address.headerLine", { line: numberText(headerLine) })}
                </p>
              ) : null}
              <p id={`${headersId}-help`} className="text-muted-foreground text-xs">
                {t(
                  what === "playlist"
                    ? "web.admin.tv.live.address.headersHelpPlaylist"
                    : "web.admin.tv.live.address.headersHelp",
                )}
              </p>
            </div>
          ) : null}
        </>
      ) : null}
      {stored ? (
        <Button
          type="button"
          variant="ghost"
          size="sm"
          onClick={() => onChange(emptyAddress("keep"))}
        >
          {t("web.admin.tv.live.address.keep")}
        </Button>
      ) : null}
    </fieldset>
  );
}
