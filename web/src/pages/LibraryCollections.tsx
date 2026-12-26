import { useCollectionChannels, type OfferChannel } from "@/components/tv/useCollectionChannels";
import { useMemo } from "react";
import { Link } from "react-router";
import { SquareKanban } from "lucide-react";
import type {
  Collection,
  LibraryTabCollection,
  LibraryTabGroup,
  LibraryTabUngrouped,
} from "@/api/types";
import { useCollections } from "@/hooks/queries/collections";
import { useLibraryCollections } from "@/hooks/queries/libraryCollections";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useT } from "@/i18n";
import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { CollectionPosterCard } from "@/components/collections/CollectionPosterCard";
import {
  CollectionAllowMenu,
  useAllowCollectionDialog,
  useAllowServerCollectionDialog,
  type ServerCollectionTarget,
} from "@/components/profiles/useAllowCollectionDialog";
import { useUICustomization } from "@/hooks/useUICustomization";
import { useProfiles } from "@/hooks/queries/profiles";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { ownerName } from "@/lib/collections/personalOwnership";
import { SERVER_SCOPE } from "@/lib/collections/scope";
import { cardGridClasses } from "@/lib/uiCustomization";
import { useAppLanguage } from "@/i18n";

interface LibraryCollectionsProps {
  libraryId: number;
}

export default function LibraryCollections({ libraryId }: LibraryCollectionsProps) {
  const t = useT();
  const { data, isLoading } = useLibraryCollections(libraryId);
  const actingAdmin = useIsActingAdmin();
  const groups = data?.groups ?? [];
  const hasUserCollections = groups.some(
    (g) => g.kind === "user_collections" && g.collections.length > 0,
  );
  const allowServer = useAllowServerCollectionDialog();
  const channels = useCollectionChannels();
  const allowPersonal = useAllowCollectionDialog(hasUserCollections);
  const { data: personalCollections } = useCollections(allowPersonal.openFor !== undefined);
  const personalById = useMemo(
    () => new Map((personalCollections ?? []).map((collection) => [collection.id, collection])),
    [personalCollections],
  );
  const { cardPresentation } = useUICustomization();
  const gridClasses = cardGridClasses(cardPresentation.poster_size);

  if (isLoading) {
    return (
      <div className="page-shell py-6 sm:py-8">
        <div className={gridClasses}>
          {Array.from({ length: 24 }, (_, i) => (
            <div key={i}>
              <Skeleton className="aspect-[2/3] rounded-lg" />
              <Skeleton className="mt-2 h-4 w-3/4" />
            </div>
          ))}
        </div>
      </div>
    );
  }

  const ungroupedData = data?.ungrouped ?? null;
  const ungrouped = ungroupedData?.collections ?? [];

  if (groups.length === 0 && ungrouped.length === 0) {
    return (
      <div className="page-shell py-6 sm:py-8">
        <Card className="surface-panel overflow-hidden rounded-[2rem] border-0 shadow-none">
          <CardContent className="py-10 text-center">
            <p className="text-lg font-semibold">{t("web.library.collections.emptyTitle")}</p>
            {actingAdmin ? (
              <Link
                to={SERVER_SCOPE.paths.list({ libraryId })}
                className="text-primary mt-2 inline-block text-sm font-medium hover:underline"
              >
                {t("web.library.collections.create")}
              </Link>
            ) : (
              <p className="text-muted-foreground mt-2 text-sm">
                {t("web.library.collections.emptyBody")}
              </p>
            )}
          </CardContent>
        </Card>
      </div>
    );
  }

  return (
    <div className="page-shell space-y-6 py-6 sm:py-8">
      <div className="page-header gap-5">
        <div className="space-y-3">
          <h1 className="page-title text-[clamp(2rem,4vw,3rem)]">
            {t("web.library.collections.title")}
          </h1>
          <p className="page-subtitle text-sm sm:text-base">
            {t("web.library.collections.subtitle")}
          </p>
        </div>
        {actingAdmin ? (
          <Button asChild variant="outline" size="sm">
            <Link to={SERVER_SCOPE.paths.list({ libraryId, view: "arrange" })}>
              <SquareKanban aria-hidden />
              {t("web.library.collections.arrange")}
            </Link>
          </Button>
        ) : null}
      </div>
      <div className="space-y-8">
        {buildRenderOrder(groups, ungroupedData).map((item) =>
          item.kind === "ungrouped" ? (
            <UngroupedGroupSection
              key="ungrouped"
              collections={item.collections}
              libraryId={libraryId}
              gridClasses={gridClasses}
              onAllowServer={allowServer.openFor}
              offerChannel={channels.offer}
            />
          ) : (
            <GroupSection
              key={item.group.id}
              group={item.group}
              libraryId={libraryId}
              gridClasses={gridClasses}
              onAllowServer={allowServer.openFor}
              offerChannel={channels.offer}
              onAllowPersonal={allowPersonal.openFor}
              personalById={personalById}
            />
          ),
        )}
      </div>
      {channels.dialog}
      {allowServer.dialog}
      {allowPersonal.dialog}
    </div>
  );
}

// Build a unified render order from groups + (optional) ungrouped, sorted by
// each item's effective sort position.
type RenderItem =
  | { kind: "group"; group: LibraryTabGroup }
  | { kind: "ungrouped"; collections: LibraryTabCollection[] };

function buildRenderOrder(
  groups: LibraryTabGroup[],
  ungroupedData: LibraryTabUngrouped | null,
): RenderItem[] {
  type Slot = { order: number; item: RenderItem };
  const slots: Slot[] = groups.map((g) => ({
    order: g.sort_order,
    item: { kind: "group" as const, group: g },
  }));
  if (ungroupedData && ungroupedData.collections.length > 0) {
    slots.push({
      order: ungroupedData.sort_order,
      item: { kind: "ungrouped" as const, collections: ungroupedData.collections },
    });
  }
  slots.sort((a, b) => a.order - b.order);
  return slots.map((s) => s.item);
}

function UngroupedGroupSection({
  collections,
  libraryId,
  gridClasses,
  onAllowServer,
  offerChannel,
}: {
  collections: LibraryTabCollection[];
  libraryId: number;
  gridClasses: string;
  onAllowServer?: (collection: ServerCollectionTarget) => void;
  offerChannel: OfferChannel;
}) {
  return (
    <section>
      <div className={gridClasses}>
        {collections.map((c) => (
          <CollectionPosterCard
            key={c.id}
            collection={c}
            kind="regular"
            libraryId={libraryId}
            menu={
              <CollectionAllowMenu
                name={c.title}
                onAllow={onAllowServer && (() => onAllowServer(c))}
                channel={offerChannel({ id: c.id, title: c.title, personal: false })}
              />
            }
          />
        ))}
      </div>
    </section>
  );
}

function GroupSection({
  group,
  libraryId,
  gridClasses,
  onAllowServer,
  offerChannel,
  onAllowPersonal,
  personalById,
}: {
  group: LibraryTabGroup;
  libraryId: number;
  gridClasses: string;
  onAllowServer?: (collection: ServerCollectionTarget) => void;
  offerChannel: OfferChannel;
  onAllowPersonal?: (collection: Collection) => void;
  personalById: ReadonlyMap<string, Collection>;
}) {
  useAppLanguage();
  const { data: profiles = [] } = useProfiles();
  const { profile } = useCurrentProfile();
  // Personal collections from another profile on the login carry its name.
  const byline = (c: LibraryTabCollection) =>
    group.kind === "user_collections" &&
    profile &&
    c.creator_profile_id &&
    c.creator_profile_id !== profile.id
      ? ownerName(profiles, c.creator_profile_id)
      : undefined;
  return (
    <section>
      <h2 className="mb-3 text-lg font-semibold">{group.name}</h2>
      <div className={gridClasses}>
        {group.collections.map((c) => {
          const personal = group.kind === "user_collections";
          const own = personalById.get(c.id);
          const onAllow = personal
            ? own && onAllowPersonal && (() => onAllowPersonal(own))
            : onAllowServer && (() => onAllowServer(c));
          const channel =
            !personal || (profile && c.creator_profile_id === profile.id)
              ? offerChannel({ id: c.id, title: c.title, personal })
              : undefined;
          const menu = <CollectionAllowMenu name={c.title} onAllow={onAllow} channel={channel} />;
          return (
            <CollectionPosterCard
              key={c.id}
              collection={c}
              kind={group.kind}
              libraryId={libraryId}
              ownerName={byline(c)}
              menu={menu}
            />
          );
        })}
      </div>
    </section>
  );
}
