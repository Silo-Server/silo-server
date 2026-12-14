import { loadErrorDescription } from "@/components/loadErrorDescription";
import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";

export function SubtitleSettingsLoadError({
  failure,
}: {
  failure: { error: unknown; isFetching: boolean; refetch: () => Promise<unknown> };
}) {
  const t = useT();
  return (
    <div className="flex flex-wrap items-center gap-2">
      <p role="alert" className="text-sm opacity-75">
        {loadErrorDescription(failure.error)}
      </p>
      <Button
        type="button"
        variant="outline"
        size="sm"
        disabled={failure.isFetching}
        onClick={() => void failure.refetch()}
      >
        {t("common.retry")}
      </Button>
    </div>
  );
}
