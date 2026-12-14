import { Loader2 } from "lucide-react";
import type { RequestVersion } from "@/api/types";
import { useRequestPicks, type RequestOptionPrompt } from "@/hooks/useRequestOptionPrompt";
import { useServerText, useT } from "@/i18n";
import { RequestOptionFields } from "./RequestOptionFields";
import { Button } from "./ui/button";

export function RequestVersionDropdown({
  prompt,
  busy,
  onSeasons,
  inDialog = false,
}: {
  prompt: RequestOptionPrompt | null;
  busy: boolean;
  inDialog?: boolean;
  onSeasons?: (version: RequestVersion) => void;
}) {
  const text = useServerText();
  const t = useT();
  const { fields, chosen } = useRequestPicks(prompt?.offer, prompt?.stale, prompt?.chooseVersion);
  if (!prompt)
    return (
      <Loader2 className="mx-auto my-6 size-5 animate-spin" aria-label={t("common.loading")} />
    );

  const version = fields.version?.version;
  const label = onSeasons
    ? text("web.requests.versions.chooseSeasons", undefined, "Choose seasons")
    : version === "both"
      ? text("web.requests.versions.requestBoth", undefined, "Request both versions")
      : version === "standard"
        ? text("web.requests.versions.requestStandard", undefined, "Request Standard")
        : version === "uhd"
          ? text("web.requests.versions.requestUHD", undefined, "Request 4K")
          : t("web.requests.request");

  return (
    <div className={inDialog ? "grid gap-4" : "shrink-0"}>
      <div className={inDialog ? undefined : "p-3"}>
        <RequestOptionFields
          {...fields}
          disabled={busy}
          offer={onSeasons ? undefined : fields.offer}
        />
      </div>
      <div className={inDialog ? undefined : "bg-popover sticky bottom-0 border-t p-3"}>
        <Button
          className="w-full"
          disabled={busy || (onSeasons ? !version : !chosen)}
          onClick={() => {
            if (onSeasons && version) onSeasons(version);
            else if (chosen) void prompt.submit(chosen);
          }}
        >
          {busy ? <Loader2 aria-hidden className="size-4 animate-spin" /> : null}
          {label}
        </Button>
      </div>
    </div>
  );
}
