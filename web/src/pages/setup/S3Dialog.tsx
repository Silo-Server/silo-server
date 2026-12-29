import { useId, useState, type ReactNode } from "react";
import { ChevronDown } from "lucide-react";

import { v2ErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import {
  useCheckAdminSettingsConnection,
  useSaveSetupAnswers,
} from "@/hooks/queries/admin/settings";
import { useT } from "@/i18n";

import { EMPTY_S3, regionFromEndpoint, s3Check, s3Settings, type S3Fields } from "./s3Setup";
import { withScheme } from "./webAddress";

const ENDPOINT_EXAMPLE = "https://s3.us-east-1.amazonaws.com";

/** Tests a bucket and saves it as the server's storage, without leaving setup. */
export function S3Dialog({
  open,
  onOpenChange,
  onSaved,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /** The settings are saved; the server uses them once it restarts. */
  onSaved: () => void;
}) {
  const [busy, setBusy] = useState(false);
  return (
    // A save on its way can't be taken back by closing.
    <Dialog open={open} onOpenChange={busy ? undefined : onOpenChange}>
      <DialogContent
        className="grid-rows-[auto_minmax(0,1fr)] overflow-hidden sm:max-w-lg"
        showCloseButton={!busy}
      >
        <S3Form
          busy={busy}
          setBusy={setBusy}
          onCancel={() => onOpenChange(false)}
          onSaved={onSaved}
        />
      </DialogContent>
    </Dialog>
  );
}

function S3Form({
  busy,
  setBusy,
  onCancel,
  onSaved,
}: {
  busy: boolean;
  setBusy: (busy: boolean) => void;
  onCancel: () => void;
  onSaved: () => void;
}) {
  const t = useT();
  const id = useId();
  const [fields, setFields] = useState<S3Fields>(EMPTY_S3);
  const [error, setError] = useState<string | null>(null);
  const [more, setMore] = useState(false);
  const check = useCheckAdminSettingsConnection();
  const save = useSaveSetupAnswers();

  function change(patch: Partial<S3Fields>) {
    setFields((current) => ({ ...current, ...patch }));
    setError(null);
  }

  /** What stops this bucket from being used, or null once it is saved. */
  async function testAndSave(): Promise<string | null> {
    if (!fields.endpoint.trim() || !fields.bucket.trim()) {
      return t("web.admin.backups.s3.blocker.fields");
    }
    if (!fields.accessKey.trim() || !fields.secretKey.trim()) {
      return t("web.setup.s3.keysRequired");
    }
    const settings = s3Settings(fields);
    try {
      const [artwork, privateFiles] = await Promise.all([
        check.mutateAsync({ kind: "s3_public", body: s3Check(settings, "public") }),
        check.mutateAsync({ kind: "s3_private", body: s3Check(settings, "private") }),
      ]);
      if (!artwork.success) return artwork.message;
      if (!privateFiles.success) {
        return t("web.setup.s3.privateFailed", { message: privateFiles.message });
      }
    } catch (err) {
      return v2ErrorText(err, t("web.admin.settings.storage.s3.checkFailed"));
    }
    try {
      await save(settings);
      return null;
    } catch (err) {
      return v2ErrorText(err, t("web.setup.storage.saveFailed"));
    }
  }

  async function submit() {
    setBusy(true);
    setError(null);
    const problem = await testAndSave();
    setBusy(false);
    if (problem === null) onSaved();
    else setError(problem);
  }

  return (
    <>
      <DialogHeader>
        <DialogTitle>{t("web.setup.s3.title")}</DialogTitle>
        <DialogDescription className="wrap-anywhere">{t("web.setup.s3.body")}</DialogDescription>
      </DialogHeader>
      <form
        noValidate
        className="setup-dialog-scroll"
        onSubmit={(event) => {
          event.preventDefault();
          if (!busy) void submit();
        }}
      >
        <fieldset disabled={busy} className="setup-fields">
          <TextField
            id={`${id}-endpoint`}
            label={t("web.admin.settings.storage.s3.endpoint")}
            hint={t("web.setup.s3.endpointHint")}
            type="url"
            value={fields.endpoint}
            placeholder={ENDPOINT_EXAMPLE}
            onChange={(endpoint) => change({ endpoint })}
            onBlur={() => change({ endpoint: withScheme(fields.endpoint) })}
          />
          <TextField
            id={`${id}-bucket`}
            label={t("web.admin.settings.storage.s3.bucket")}
            hint={t("web.setup.s3.bucketHint")}
            value={fields.bucket}
            onChange={(bucket) => change({ bucket })}
          />
          <TextField
            id={`${id}-access`}
            label={t("web.admin.settings.storage.s3.accessKey")}
            value={fields.accessKey}
            onChange={(accessKey) => change({ accessKey })}
          />
          <TextField
            id={`${id}-secret`}
            label={t("web.admin.settings.storage.s3.secretKey")}
            type="password"
            value={fields.secretKey}
            onChange={(secretKey) => change({ secretKey })}
          />
          <button
            type="button"
            className="setup-more"
            aria-expanded={more}
            aria-controls={`${id}-more`}
            onClick={() => setMore((shown) => !shown)}
          >
            {t("web.setup.s3.more")}
            <ChevronDown className="size-4" aria-hidden="true" />
          </button>
          <div id={`${id}-more`} hidden={!more} className="setup-fields">
            <TextField
              id={`${id}-region`}
              label={t("web.admin.settings.storage.s3.region")}
              hint={t("web.admin.settings.storage.s3.regionDescription")}
              value={fields.region}
              placeholder={regionFromEndpoint(fields.endpoint)}
              onChange={(region) => change({ region })}
            />
            <TextField
              id={`${id}-folder`}
              label={t("web.admin.settings.storage.s3.keyPrefix")}
              hint={t("web.setup.s3.folderHint")}
              value={fields.folder}
              onChange={(folder) => change({ folder })}
            />
            <TextField
              id={`${id}-private`}
              label={t("web.setup.s3.privateBucket")}
              hint={t("web.setup.s3.privateBucketHint")}
              value={fields.privateBucket}
              onChange={(privateBucket) => change({ privateBucket })}
            />
            <div className="flex items-start gap-6">
              <div className="min-w-0 flex-1">
                <Label htmlFor={`${id}-path`}>{t("web.admin.settings.storage.s3.pathStyle")}</Label>
                <p id={`${id}-path-hint`} className="text-muted-foreground mt-1 text-xs">
                  {t("web.admin.settings.storage.s3.pathStyleDescription")}
                </p>
              </div>
              <Switch
                id={`${id}-path`}
                checked={fields.pathStyle}
                aria-describedby={`${id}-path-hint`}
                onCheckedChange={(pathStyle) => change({ pathStyle })}
              />
            </div>
          </div>
        </fieldset>
        {/* Stays in view while the fields scroll behind it. */}
        <div className="setup-dialog-end">
          {error ? (
            <p role="alert" className="text-destructive text-sm wrap-anywhere">
              {error}
            </p>
          ) : null}
          <DialogFooter>
            <Button type="button" variant="ghost" disabled={busy} onClick={onCancel}>
              {t("common.cancel")}
            </Button>
            <Button type="submit" disabled={busy}>
              {busy ? t("web.admin.common.connectionCheck.checking") : t("web.setup.s3.submit")}
            </Button>
          </DialogFooter>
        </div>
      </form>
    </>
  );
}

/** A value copied from another service: never translated, corrected or remembered. */
function TextField({
  id,
  label,
  hint,
  type = "text",
  value,
  placeholder,
  onChange,
  onBlur,
}: {
  id: string;
  label: string;
  hint?: ReactNode;
  type?: "text" | "url" | "password";
  value: string;
  placeholder?: string;
  onChange: (value: string) => void;
  onBlur?: () => void;
}) {
  return (
    <div className="setup-field">
      <Label htmlFor={id}>{label}</Label>
      <Input
        id={id}
        type={type}
        dir="ltr"
        value={value}
        placeholder={placeholder}
        autoComplete={type === "password" ? "new-password" : "off"}
        autoCapitalize="none"
        spellCheck={false}
        aria-describedby={hint ? `${id}-hint` : undefined}
        onChange={(event) => onChange(event.target.value)}
        onBlur={onBlur}
      />
      {hint ? (
        <p id={`${id}-hint`} className="text-muted-foreground text-xs">
          {hint}
        </p>
      ) : null}
    </div>
  );
}
