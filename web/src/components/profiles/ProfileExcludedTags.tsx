import { useId, useRef, useState, type KeyboardEvent } from "react";
import { Check } from "lucide-react";

import { TAG_FIELD_CLASS, TagChip, TagOption, TagSuggestions } from "@/components/TagInput";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import { useCatalogCustomTags, type CustomTagCount } from "@/hooks/queries/customTags";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { isImeComposing } from "@/lib/imeComposition";
import type { ProfileDraft } from "@/lib/profile-management";
import { cn } from "@/lib/utils";
import { ProfileSwitchCard } from "./ProfileSwitchCard";

const tagKey = (tag: string) => tag.trim().toLowerCase();

/**
 * The profile editor's tag limit: a switch, and when it is on, the custom
 * tags whose titles the profile can't see, picked from the tags titles carry.
 * Turning the switch off keeps the picked tags in the draft, as the library
 * card keeps its libraries. With no custom tags on any title and none picked,
 * a note stands in for the card.
 */
type TagDraft = Pick<ProfileDraft, "excludedTagsEnabled" | "excludedTags">;

export function ProfileExcludedTags({
  draft: { excludedTagsEnabled: enabled, excludedTags: tags },
  error,
  profileContext,
  onChange,
}: {
  draft: TagDraft;
  error?: string;
  /** Lists the tags as this profile instead of the active one, as the editor saves. */
  profileContext?: ProfileRequestContextSnapshot;
  onChange: (change: Partial<TagDraft>) => void;
}) {
  const t = useT();
  const available = useCatalogCustomTags(profileContext);

  if (available.isPending) return null;
  // The switch stays while it is on, so it can be turned off again.
  if ((available.data?.length ?? 0) === 0 && tags.length === 0 && !enabled) {
    return (
      <div className="border-border space-y-0.5 rounded-md border p-3">
        <p className="text-sm font-medium">{t("web.profiles.excludedTags.title")}</p>
        <p className="text-muted-foreground text-xs">
          {available.isError
            ? t("web.profiles.excludedTags.loadFailed")
            : t("web.profiles.excludedTags.noTags")}
        </p>
      </div>
    );
  }

  return (
    <ProfileSwitchCard
      label={t("web.profiles.excludedTags.title")}
      hint={t("web.profiles.excludedTags.hint")}
      checked={enabled}
      onCheckedChange={(checked) => onChange({ excludedTagsEnabled: checked })}
    >
      {enabled ? (
        <div className="space-y-2 pb-1">
          <TagPicker
            available={available.data ?? []}
            tags={tags}
            onChange={(next) => onChange({ excludedTags: next })}
          />
          {available.isError ? (
            <p className="text-muted-foreground text-xs">
              {t("web.profiles.excludedTags.loadFailed")}
            </p>
          ) : null}
          {error ? <p className="text-destructive text-sm">{error}</p> : null}
        </div>
      ) : null}
    </ProfileSwitchCard>
  );
}

/** Picked tags as removable chips, and a searchable list of the others. */
function TagPicker({
  available,
  tags,
  onChange,
}: {
  available: CustomTagCount[];
  tags: string[];
  onChange: (tags: string[]) => void;
}) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [active, setActive] = useState(0);
  const listboxId = useId();
  const anchorRef = useRef<HTMLDivElement>(null);

  const picked = new Set(tags.map(tagKey));
  const query = search.trim().toLowerCase();
  const options = available.filter((entry) => !query || entry.tag.toLowerCase().includes(query));
  const index = Math.min(active, Math.max(options.length - 1, 0));
  const activeId = options[index] ? `${listboxId}-${index}` : undefined;

  function toggle(tag: string) {
    onChange(
      picked.has(tagKey(tag)) ? tags.filter((x) => tagKey(x) !== tagKey(tag)) : [...tags, tag],
    );
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (isImeComposing(event)) return;
    const last = options.length - 1;
    if (event.key === "ArrowDown") {
      event.preventDefault();
      setOpen(true);
      setActive(Math.min(index + 1, last));
    } else if (event.key === "ArrowUp") {
      event.preventDefault();
      setActive(Math.max(index - 1, 0));
    } else if (event.key === "Enter") {
      event.preventDefault();
      const option = options[index];
      if (open && option) toggle(option.tag);
    } else if (event.key === "Escape" && open) {
      event.preventDefault();
      event.stopPropagation();
      setOpen(false);
    } else if (event.key === "Backspace" && !search && tags.length > 0) {
      onChange(tags.slice(0, -1));
    }
  }

  const field = (
    <div ref={anchorRef} className={TAG_FIELD_CLASS}>
      {tags.map((tag) => (
        <TagChip key={tag} tag={tag} onRemove={() => toggle(tag)} />
      ))}
      <input
        role="combobox"
        aria-label={t("web.profiles.excludedTags.search")}
        aria-expanded={open}
        aria-controls={open ? listboxId : undefined}
        aria-autocomplete="list"
        aria-activedescendant={open ? activeId : undefined}
        value={search}
        placeholder={tags.length === 0 ? t("web.profiles.excludedTags.search") : ""}
        onFocus={() => {
          setActive(0);
          setOpen(true);
        }}
        onClick={() => setOpen(true)}
        onChange={(event) => {
          setSearch(event.target.value);
          setActive(0);
          setOpen(true);
        }}
        onKeyDown={handleKeyDown}
        className="placeholder:text-muted-foreground min-w-[8rem] flex-1 bg-transparent text-sm outline-none"
      />
    </div>
  );

  return (
    <TagSuggestions
      open={open}
      onOpenChange={setOpen}
      anchorRef={anchorRef}
      listboxId={listboxId}
      activeId={open ? activeId : undefined}
      listLabel={t("web.profiles.excludedTags.title")}
      multiselectable
      contentClassName="w-[min(max(var(--radix-popover-trigger-width),18rem),calc(100vw_-_1rem))]"
      field={field}
    >
      {!open ? null : options.length === 0 ? (
        <p role="status" className="text-muted-foreground px-2 py-1.5 text-sm">
          {t("web.ui.select.noMatches")}
        </p>
      ) : (
        options.map((option, i) => {
          const selected = picked.has(tagKey(option.tag));
          const number = option.title_count.toLocaleString(formatLocale());
          return (
            <TagOption
              key={option.tag}
              id={`${listboxId}-${i}`}
              selected={selected}
              active={i === index}
              label={t("web.ui.facetValuePicker.optionLabel", {
                value: option.tag,
                count: option.title_count,
                number,
              })}
              onHover={() => setActive(i)}
              onPick={() => toggle(option.tag)}
            >
              <Check
                aria-hidden
                className={cn("size-4 shrink-0", selected ? "opacity-100" : "opacity-0")}
              />
              <span dir="auto" className="min-w-0 flex-1 truncate">
                {option.tag}
              </span>
              <span className="text-muted-foreground shrink-0 text-xs tabular-nums">
                {t("web.profiles.excludedTags.titleCount", { count: option.title_count, number })}
              </span>
            </TagOption>
          );
        })
      )}
    </TagSuggestions>
  );
}
