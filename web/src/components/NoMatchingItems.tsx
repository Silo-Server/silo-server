import { useT } from "@/i18n";

/** Says that the filters of a library's page match nothing in it. */
export default function NoMatchingItems({ onClearFilters }: { onClearFilters?: () => void }) {
  const t = useT();
  return (
    <div className="text-muted-foreground flex flex-col items-center gap-3 py-12 text-center">
      <p>{t("web.library.browse.noMatches")}</p>
      {onClearFilters ? (
        <button
          type="button"
          onClick={onClearFilters}
          className="text-primary text-sm font-medium hover:underline"
        >
          {t("web.library.browse.clearFilters")}
        </button>
      ) : null}
    </div>
  );
}
