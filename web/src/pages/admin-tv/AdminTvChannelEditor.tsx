import { useEffect, useId, useMemo, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ArrowLeft, Trash2 } from "lucide-react";
import { Link, useLocation, useNavigate, useParams } from "react-router";
import { toast } from "sonner";

import {
  adminTvScope,
  captureAdminTvAuthority,
  deleteAdminTvChannel,
  getAdminTvChannel,
  getAdminTvChannelNumbers,
  getAdminTvChannelOnAir,
  isTvEditConflict,
  type AdminTvChannel,
  type AdminTvOnAirProgram,
  type AdminTvWarning,
  type Guarded,
} from "@/api/v2/adminTv";
import { readableErrorText } from "@/api/v2/request";
import { EditorConflict } from "@/components/admin/EditorConflict";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { SaveBar } from "@/components/SaveBar";
import { ChannelBadge } from "@/components/tv/ChannelBadge";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { UnsavedChangesGuard } from "@/components/UnsavedChangesGuard";
import { useAdminCollections } from "@/hooks/queries/admin/collections";
import { useAdminLibraries } from "@/hooks/queries/admin/libraries";
import { useLiveAccessActive } from "@/hooks/queries/admin/liveAccess";
import { adminTvKeys, useAdminTvCollections, useInvalidateAdminTv } from "@/hooks/queries/admin/tv";
import { useDebounce } from "@/hooks/useDebounce";
import { useAuth } from "@/hooks/useAuth";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useMounted } from "@/hooks/useMounted";
import { useHasUnsavedChanges, useReportUnsavedChanges } from "@/hooks/useUnsavedChanges";
import { useT, type MessageKey } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import {
  KEEP_LOGO,
  logoPreviewUrl,
  logoTooLarge,
  logoWrite,
  rebaseLogo,
  type LogoDraft,
} from "./logoDraft";
import { ChannelCollectionsPanel } from "./ChannelCollectionsPanel";
import { ChannelAccessPanel } from "./liveAccess/ChannelAccessPanel";
import { staysDeleted } from "./channelList";
import { ChannelIdentityPanel } from "./ChannelIdentityPanel";
import { ChannelPlaysPanel } from "./ChannelPlaysPanel";
import { LiveChannelEditor } from "./LiveChannelEditor";
import { OnAirDialog } from "./OnAirDialog";
import { OnScreenLogoPanel } from "./OnScreenLogoPanel";
import { focusControl, focusStart } from "./builderFocus";
import { presetStart, type NewChannelState } from "./channelPresets";
import {
  collectionOrderAllowed,
  playsNothingUntilSaved,
  randomSeed,
  ruleChanged,
  ruleDraftOf,
  ruleWriteBody,
  selectsNothing,
  sourceCollections,
  videoLibraries,
  withoutGoneLibraries,
  type RuleDraft,
} from "./channelRule";
import { useChannelMemberships } from "./useChannelMemberships";
import type { ChannelSavePlan } from "./channelSave";
import { useChannelEditor } from "./useChannelEditor";
import {
  CHANNEL_DETAIL_LABEL,
  channelCreateBody,
  channelDetailsOf,
  channelPatch,
  isBadChannelNumber,
  GUIDE_MIN_SECONDS_MAX,
  IDENTITY_FIELDS,
  newChannelDetails,
  parseGuideMin,
  type ChannelDetails,
  type IdentityField,
} from "./tvDrafts";
import { LoadedRecord, type LoadedRecordText } from "./LoadedRecord";
import { ReloadNotice, TvWarnings, TvWriteError, type ReloadOutcome } from "./tvPresentation";
import { scheduleFacts } from "./tvText";
import { rebase, useSingleFlight } from "./useGuardedEditor";

const LIST = "/admin/live/channels";
const channelPath = (id: string) => `${LIST}/${encodeURIComponent(id)}`;

const LOAD_TEXT: LoadedRecordText = {
  notFoundTitle: "web.admin.tv.channels.notFoundTitle",
  notFoundDescription: "web.admin.tv.channels.notFoundDescription",
  all: "web.admin.tv.channels.all",
  loadFailedTitle: "web.admin.tv.channels.loadFailedTitle",
  loading: "web.admin.tv.channels.loadingOne",
};

const RULE_LABEL: Record<keyof RuleDraft, MessageKey> = {
  collectionIds: "web.admin.tv.builder.sources.collections",
  seriesIds: "web.admin.tv.builder.sources.series",
  sourcesMatch: "web.admin.tv.builder.sources.title",
  filter: "web.admin.tv.builder.plays.rules",
  versions: "web.admin.tv.builder.versions.title",
  ordering: "web.admin.tv.rule.ordering.label",
  seed: "web.admin.tv.rule.ordering.seedLabel",
  seasons: "web.admin.tv.builder.episodes.title",
  skipSpecials: "web.admin.tv.builder.episodes.title",
  mentions: "web.admin.tv.builder.episodes.title",
  storedMentions: "web.admin.tv.builder.episodes.title",
  balance: "web.admin.tv.builder.how.balance",
  episodesPerTurn: "web.admin.tv.builder.how.perTurn",
  start: "web.admin.tv.builder.how.start",
};

/** The members of a rule the server can refuse, on its own or as part of a new channel. */
const RULE_FIELD = /^(schedule_rule\.)?(sources|filter|episodes|versions|rotation|ordering|seed)/;

/** The members of the on-screen logo the server can refuse. */
const SCREEN_LOGO_FIELD = /^on_screen_logo/;

/**
 * The channel builder, at `/admin/live/channels/new` and at a channel's own
 * address. A channel created here stays on the page it was built on: the
 * address moves to the channel's once everything is saved.
 */
export default function AdminTvChannelEditor() {
  useAuth();
  const { id } = useParams<{ id: string }>();
  const location = useLocation();
  // The channel this page created, and the visit to "new" it was created on:
  // moving to its address must not start the page over.
  const [created, setCreated] = useState<{ id: string; key: string } | null>(null);
  const visit = id === undefined ? location.key : id === created?.id ? created.key : id;
  const preset = (location.state as NewChannelState | null)?.preset;
  if (id !== undefined && id !== created?.id)
    return (
      <LoadedRecord
        key={`${adminTvScope()}:${visit}`}
        read={(authority) => getAdminTvChannel(id, authority)}
        listHref={LIST}
        text={LOAD_TEXT}
      >
        {(loaded) =>
          // A live channel plays its source: it has its own page, without a schedule.
          loaded.value.live ? (
            <LiveChannelEditor initial={loaded} />
          ) : (
            <ChannelBuilder initial={loaded} />
          )
        }
      </LoadedRecord>
    );
  return (
    <ChannelBuilder
      key={`${adminTvScope()}:${visit}`}
      initial={null}
      preset={id === undefined ? preset : undefined}
      onCreated={(channelId) =>
        setCreated((current) =>
          current?.id === channelId ? current : { id: channelId, key: location.key },
        )
      }
    />
  );
}

function ChannelBuilder({
  initial,
  preset,
  onCreated,
}: {
  initial: Guarded<AdminTvChannel> | null;
  /** A new channel's starting point. */
  preset?: string;
  onCreated?: (id: string) => void;
}) {
  const t = useT();
  const navigate = useNavigate();
  const invalidate = useInvalidateAdminTv();
  const [authority] = useState(() => initial?.profileContext ?? captureAdminTvAuthority());
  const tvCollections = useAdminTvCollections();
  const libraries = useAdminLibraries();
  const collections = useAdminCollections();
  const [start] = useState(() => presetStart(initial ? null : preset));

  // The channel as the server last answered it; null until it is created.
  const {
    editor,
    conflict,
    conflictText,
    markConflict,
    error,
    fieldErrors,
    saveFailed,
    clearError,
    clearFieldError,
    busy,
    save: saveParts,
    reload,
  } = useChannelEditor<null>(initial);
  const channel = editor?.value;
  const active = useLiveAccessActive();
  const [openedAt] = useState(() => Date.now());
  const stored = channel?.schedule_rule;
  useDocumentTitle(channel?.name ?? t("web.admin.tv.builder.newTitle"));

  // The admin's inputs. A reload after a conflict keeps whatever was changed
  // here and refreshes only what was left alone.
  const [details, setDetails] = useState(() =>
    initial ? channelDetailsOf(initial.value) : newChannelDetails(),
  );
  const [rule, setRule] = useState(() =>
    initial ? ruleDraftOf(initial.value.schedule_rule) : start.rule,
  );
  const [logo, setLogo] = useState<LogoDraft>(KEEP_LOGO);
  const [screenImage, setScreenImage] = useState<LogoDraft>(KEEP_LOGO);
  const { memberships, setMemberships, membershipsDirty, followMemberships, changes } =
    useChannelMemberships(initial?.value.collection_ids ?? []);
  // The shuffle order of a first rule, drawn here so the preview shows the
  // order the save stores.
  const [firstSeed] = useState(randomSeed);
  // Libraries the rule names that no longer exist. Only a list asked for after
  // the rule was read says so: an older one may lack a library that is merely new.
  const [ruleRead, setRuleRead] = useState(1);
  const [checkedRead, setCheckedRead] = useState(0);
  const unlisted = libraries.data
    ? rule.filter.library_ids.filter((id) => !libraries.data.some((library) => library.id === id))
    : [];
  const mustCheck = rule.filter.library_ids.length > 0 && checkedRead !== ruleRead;
  const rereadLibraries = libraries.refetch;
  useEffect(() => {
    if (!mustCheck) return;
    void rereadLibraries().then((read) => {
      if (read.isSuccess) setCheckedRead(ruleRead);
    });
  }, [mustCheck, rereadLibraries, ruleRead]);
  const goneLibraries = checkedRead === ruleRead ? unlisted : [];
  const allLibrariesGone =
    goneLibraries.length > 0 && goneLibraries.length === rule.filter.library_ids.length;
  const [warnings, setWarnings] = useState<AdminTvWarning[]>([]);
  const [reloaded, setReloaded] = useState<ReloadOutcome | null>(null);
  const [nameError, setNameError] = useState("");
  const [guideMinError, setGuideMinError] = useState("");
  const [guideMinShown, setGuideMinShown] = useState(0);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [deleted, setDeleted] = useState(false);
  // What is on while a changed rule waits for the admin's word on it.
  const [onAir, setOnAir] = useState<{ program: AdminTvOnAirProgram; viewers: number } | null>(
    null,
  );
  const asking = useSingleFlight();
  // Counts the questions asked, and moves on when the edits one is about are discarded.
  const asked = useRef(0);
  // An edit made while a save runs, or asks what is on, would be lost.
  const locked = busy || asking.pending;
  // Edits are discarded with the page: nothing is saved once it is left.
  const onPage = useMounted();
  const deletion = useSingleFlight();

  // What the server says of the number typed: who else has it, and the next
  // free one. A new channel's number starts at that, unless the admin typed
  // one first.
  const typedNumber = useDebounce(details.number.trim(), 300);
  const numbers = useQuery({
    queryKey: [...adminTvKeys.all(), "numbers", typedNumber, channel?.updated_at ?? ""],
    queryFn: ({ signal }) =>
      getAdminTvChannelNumbers(typedNumber, { signal, profileContext: authority }),
    staleTime: 10_000,
    retry: false,
  });
  const [numberTouched, setNumberTouched] = useState(initial !== null);
  // The number a new channel started at, which is not the admin's own entry.
  const [suggested, setSuggested] = useState("");
  if (!numberTouched && !editor && numbers.data && details.number === "") {
    setNumberTouched(true);
    // The server gives none when no next whole number is left: the field stays empty.
    if (numbers.data.next_number) {
      setSuggested(numbers.data.next_number);
      setDetails({ ...details, number: numbers.data.next_number });
    }
  }
  const numberUse = {
    // The answer is of the number as it was a moment ago: said only once it
    // is of the number shown, and never of the channel itself.
    clash:
      numbers.data?.number === details.number.trim()
        ? numbers.data.used_by.find((other) => other.id !== channel?.id)
        : undefined,
    next: numbers.data?.next_number ?? "",
  };
  const known = useMemo(() => sourceCollections(collections.data), [collections.data]);
  // The collection's own order stays chosen when the sources stop allowing it: it says so, and is not saved.
  const orderGone =
    rule.ordering === "collection_order" &&
    known !== undefined &&
    !collectionOrderAllowed(rule, known);

  const patch = channel ? channelPatch(details, channel) : {};
  // A duration the server would refuse is in no patch, and is still an edit.
  const identityDirty = channel
    ? Object.keys(patch).some((key) => key !== "on_screen_logo") ||
      details.guideMin !== channelDetailsOf(channel).guideMin
    : true;
  const detailsDirty = identityDirty || "on_screen_logo" in patch;
  // A rule in the earlier shape that names a Smart collection plays nothing
  // until it is saved in the new one: the page offers that save as it opens.
  const needsResave = playsNothingUntilSaved(stored, known);
  const ruleDirty = ruleChanged(rule, stored) || needsResave;
  const logoDirty = logo.kind !== "keep" || screenImage.kind !== "keep";
  const dirty = detailsDirty || ruleDirty || logoDirty || membershipsDirty;
  if (saveFailed && !dirty) clearError();
  /** What a channel not created yet holds of the admin's own. */
  const drafted = [
    ...(JSON.stringify(rule) !== JSON.stringify(start.rule)
      ? [t("web.admin.tv.builder.save.partPlays")]
      : []),
    ...(JSON.stringify(details) !== JSON.stringify({ ...newChannelDetails(), number: suggested })
      ? [t("web.admin.tv.builder.save.partDetails")]
      : []),
    ...(memberships.length > 0 ? [t("web.admin.tv.builder.save.partGroups")] : []),
    ...(logoDirty ? [t("web.admin.tv.builder.save.partLogo")] : []),
  ];
  // A deleted channel has nothing left to lose.
  const entered = channel ? dirty : drafted.length > 0;
  useReportUnsavedChanges(entered && !deleted, locked);
  const guarded = useHasUnsavedChanges();
  useEffect(() => {
    if (deleted && !guarded) navigate(LIST, { replace: true });
  }, [deleted, guarded, navigate]);
  // A channel created on this page takes its own address once nothing is
  // left unsaved, so the move never asks about unsaved changes.
  const createdId = initial === null ? channel?.id : undefined;
  const moved = useRef(false);
  useEffect(() => {
    if (!createdId || dirty || guarded || moved.current) return;
    moved.current = true;
    onCreated?.(createdId);
    navigate(channelPath(createdId), { replace: true });
  }, [createdId, dirty, guarded, navigate, onCreated]);

  const base = useId();
  const ids = {
    name: `${base}-name`,
    number: `${base}-number`,
    guideMin: `${base}-guide-min`,
    logo: `${base}-logo`,
    screenLogo: `${base}-screen-logo`,
    sources: `${base}-sources`,
    libraries: `${base}-libraries`,
    rules: `${base}-rules`,
  };
  const topRef = useRef<HTMLHeadingElement>(null);

  // A preset leaves one value to choose: focus starts there.
  const focusedPreset = useRef(false);
  useEffect(() => {
    if (focusedPreset.current || initial) return;
    focusedPreset.current = true;
    focusStart(start.focus, ids);
    // eslint-disable-next-line react-hooks/exhaustive-deps -- once, when the builder opens
  }, []);

  const video = useMemo(
    () =>
      videoLibraries(libraries.data ?? [], rule.filter.library_ids).map((library) => ({
        id: library.id,
        name: library.name,
        type: library.type,
      })),
    [libraries.data, rule.filter.library_ids],
  );

  function editDetails(next: ChannelDetails, field: IdentityField | null) {
    if (field === "name") setNameError("");
    if (field === "guide_min_duration_seconds") setGuideMinError("");
    if (field === "number") setNumberTouched(true);
    if (field) clearFieldError(field);
    setDetails(next);
  }
  function editRule(next: RuleDraft) {
    // A refusal of the rule is of the rule as it was sent.
    clearFieldError(RULE_FIELD);
    setRule(next);
  }

  // What stops a save, most pressing first, and what it does not stop for.
  const emptiedRule = channel !== undefined && ruleDirty && selectsNothing(rule);
  const blocked: { text: string; focus: string } | null = !details.name.trim()
    ? { text: t("web.admin.tv.builder.save.needsName"), focus: ids.name }
    : isBadChannelNumber(details.number, channel?.number)
      ? { text: t("web.admin.tv.channels.field.numberInvalid"), focus: ids.number }
      : parseGuideMin(details.guideMin) === null
        ? { text: t("web.admin.tv.builder.save.needsGuideMin"), focus: ids.guideMin }
        : logoTooLarge(logo)
          ? { text: t("web.admin.tv.channels.logo.tooLarge"), focus: ids.logo }
          : logoTooLarge(screenImage)
            ? { text: t("web.admin.tv.channels.logo.tooLarge"), focus: ids.screenLogo }
            : emptiedRule
              ? { text: t("web.admin.tv.builder.save.cannot"), focus: ids.sources }
              : ruleDirty && allLibrariesGone
                ? { text: t("web.admin.tv.builder.save.needsLibrary"), focus: ids.libraries }
                : ruleDirty && orderGone
                  ? { text: t("web.admin.tv.builder.save.cannotOrder"), focus: ids.sources }
                  : null;
  const changedParts = [
    ...(ruleDirty ? [t("web.admin.tv.builder.save.partPlays")] : []),
    ...(identityDirty && channel ? [t("web.admin.tv.builder.save.partDetails")] : []),
    ...(membershipsDirty && channel ? [t("web.admin.tv.builder.save.partGroups")] : []),
    ...(logo.kind !== "keep" ? [t("web.admin.tv.builder.save.partLogo")] : []),
    ...("on_screen_logo" in patch || screenImage.kind !== "keep"
      ? [t(CHANNEL_DETAIL_LABEL.screenLogo)]
      : []),
  ];

  /** Carries the forms over to a newer record, field by field. */
  function carryOver(previous: AdminTvChannel, latest: AdminTvChannel): ReloadOutcome {
    const detailsNow = rebase(details, channelDetailsOf(previous), channelDetailsOf(latest));
    const ruleNow = rebase(
      rule,
      ruleDraftOf(previous.schedule_rule),
      ruleDraftOf(latest.schedule_rule),
    );
    setDetails(detailsNow.next);
    setRule(ruleNow.next);
    const logoNow = rebaseLogo(logo, previous.logo_url, latest.logo_url);
    setLogo(logoNow.next);
    const screenNow = rebaseLogo(
      screenImage,
      previous.on_screen_logo_url,
      latest.on_screen_logo_url,
    );
    setScreenImage(screenNow.next);
    // Memberships the admin left alone follow the newer record too.
    followMemberships(latest.collection_ids, false);
    const named = (part: "updated" | "kept" | "overwrites") => [
      // The on-screen logo is one part of the page: its settings and its image.
      ...new Set([
        ...detailsNow[part].map((key) => t(CHANNEL_DETAIL_LABEL[key])),
        ...(screenNow[part] ? [t(CHANNEL_DETAIL_LABEL.screenLogo)] : []),
      ]),
      ...new Set(ruleNow[part].map((key) => t(RULE_LABEL[key]))),
      ...(logoNow[part] ? [t("web.admin.tv.builder.save.partLogo")] : []),
    ];
    return { updated: named("updated"), kept: named("kept"), overwrites: named("overwrites") };
  }

  /** After a conflict: the latest record, with the admin's own edits kept. */
  async function reloadLatest() {
    const moved = await reload();
    if (!moved) return;
    setRuleRead((read) => read + 1);
    setReloaded(carryOver(moved.previous, moved.latest));
  }

  function resetTo(saved: AdminTvChannel) {
    setDetails(channelDetailsOf(saved));
    setRule(ruleDraftOf(saved.schedule_rule));
    setLogo(KEEP_LOGO);
    setScreenImage(KEEP_LOGO);
    followMemberships(saved.collection_ids, true);
    setNameError("");
    setGuideMinError("");
    setGuideMinShown((count) => count + 1);
  }

  /** What is missing is said at once, at its field; only a real save takes the page's one flight. */
  function save() {
    if (conflict || locked) return;
    if (blocked) {
      if (blocked.focus === ids.name) setNameError(blocked.text);
      if (blocked.focus === ids.guideMin)
        setGuideMinError(t("web.admin.tv.channels.guideMin.range", { max: GUIDE_MIN_SECONDS_MAX }));
      focusControl(blocked.focus);
      return;
    }
    // A new rule changes what follows the program on air. What becomes of that
    // program, and of who is watching it, is the admin's to say.
    if (channel?.enabled && ruleDirty && patch.enabled !== false) return askAboutOnAir(channel.id);
    return write();
  }

  async function askAboutOnAir(id: string) {
    const ask = ++asked.current;
    const now = await asking.run(() =>
      // Not known, the program stays on, as it does without an answer.
      getAdminTvChannelOnAir(id, { profileContext: authority }).catch(() => null),
    );
    if (now === undefined || !onPage.current || ask !== asked.current) return;
    if (now?.program) setOnAir({ program: now.program, viewers: now.viewer_count });
    else await write();
  }

  async function write(replaceProgramId?: string) {
    const wantsRule = ruleDirty && !selectsNothing(rule);
    const ruleBody = wantsRule
      ? ruleWriteBody(withoutGoneLibraries(rule, goneLibraries), stored, firstSeed)
      : undefined;
    const plan: ChannelSavePlan = {
      ...(editor
        ? {
            patch,
            ...(ruleBody ? { rule: ruleBody, replaceProgramId } : {}),
            collections: changes,
          }
        : {
            // A new channel, its rule and its collections: stored together or not at all.
            create: {
              ...channelCreateBody(details),
              ...(ruleBody ? { schedule_rule: ruleBody } : {}),
              ...(memberships.length > 0 ? { collection_ids: memberships } : {}),
            },
          }),
      ...logoWrite(logo),
      ...(screenImage.kind === "keep" ? {} : { screenLogo: logoWrite(screenImage).logo }),
    };
    const saved = await saveParts(plan, authority, (landed, step, found) => {
      // Each write that landed is saved: its part of the form follows it,
      // so a later refusal leaves only the rest unsaved.
      if (step === "create" || step === "details") {
        setDetails(channelDetailsOf(landed.value));
        setGuideMinShown((count) => count + 1);
      }
      if (step === "rule" || step === "create") setRule(ruleDraftOf(landed.value.schedule_rule));
      // Every answer carries the channel's collections as they now are.
      followMemberships(landed.value.collection_ids, step === "collections" || step === "create");
      if (step === "logo") setLogo(KEEP_LOGO);
      if (step === "screenLogo") setScreenImage(KEEP_LOGO);
      // Said as soon as they are known. The collections and the logo do not
      // touch the timeline: a save of those alone leaves what is said of it.
      if (step !== "collections" && step !== "logo" && step !== "screenLogo") setWarnings(found);
    });
    void invalidate();
    if (!saved) return;
    setReloaded(null);
    toast.success(
      editor
        ? t("web.admin.tv.channels.saved")
        : t("web.admin.tv.builder.save.created", { name: saved.value.name }),
    );
    topRef.current?.focus();
  }

  const remove = () =>
    deletion.run(async () => {
      if (!editor) return;
      setDeleteError(null);
      try {
        await deleteAdminTvChannel(editor);
        void invalidate();
        toast.success(t("web.admin.tv.channels.deleted", { name: editor.value.name }));
        setDeleted(true);
      } catch (err) {
        if (isTvEditConflict(err)) {
          // Stale like any other write: the page's conflict notice offers the
          // reload, after which Delete carries the current validator.
          setConfirmDelete(false);
          markConflict();
        } else setDeleteError(readableErrorText(err, t("web.admin.tv.common.actionFailed")));
      }
    });

  // A creation names a refused rule under `schedule_rule.`: the rule's own
  // controls know it by what follows.
  const refusals = Object.fromEntries(
    Object.entries(fieldErrors).map(([key, text]) => [key.replace(/^schedule_rule\./, ""), text]),
  );
  const shownName = details.name.trim() || t("web.admin.tv.builder.newTitle");
  const placed = [
    ...IDENTITY_FIELDS,
    "collection_ids",
    ...Object.keys(refusals).filter((key) => RULE_FIELD.test(key) || SCREEN_LOGO_FIELD.test(key)),
  ];

  // Both uploads name a refused file `image`, and the logo is sent first: while
  // it is still staged, it is the one that was refused.
  const imageRefusalIsLogo = logo.kind === "upload";

  /** The channel as it is typed now. */
  const shown = {
    name: shownName,
    color: details.color || undefined,
    logo_url:
      logo.kind === "upload"
        ? logo.url || undefined
        : logo.kind === "remove"
          ? undefined
          : channel?.logo_url,
  };
  return (
    <div className={cn("space-y-5 pb-4 sm:pb-6", TOUCH_TARGETS)}>
      <UnsavedChangesGuard />
      <Button asChild variant="ghost" size="sm" className="-ms-2">
        <Link to={LIST}>
          <ArrowLeft className="size-4 rtl:rotate-180" aria-hidden="true" />
          {t("web.admin.tv.channels.all")}
        </Link>
      </Button>
      <header className="flex flex-wrap items-start justify-between gap-x-4 gap-y-3">
        <div className="flex min-w-0 items-center gap-3.5">
          <ChannelBadge channel={shown} size="lg" />
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-x-2.5 gap-y-1">
              <h1
                ref={topRef}
                tabIndex={-1}
                dir="auto"
                className="min-w-0 truncate text-2xl font-semibold tracking-[-0.02em] outline-none"
              >
                {shownName}
              </h1>
              {details.number.trim() ? (
                <Badge variant="outline" className="tabular-nums">
                  {details.number.trim()}
                </Badge>
              ) : null}
            </div>
            <p className="text-muted-foreground mt-1 text-sm">
              {channel
                ? scheduleFacts(t, channel).join(" · ")
                : t("web.admin.tv.builder.draftSubtitle")}
            </p>
          </div>
        </div>
        {channel && staysDeleted(channel) ? (
          <Button
            type="button"
            variant="outline"
            // A delete under a stale validator answers 412 and changes nothing.
            disabled={conflict || locked}
            onClick={() => setConfirmDelete(true)}
          >
            <Trash2 className="size-4" aria-hidden="true" />
            {t("web.admin.tv.channels.delete")}
          </Button>
        ) : null}
      </header>

      {conflict ? <EditorConflict onReload={reloadLatest} message={conflictText} /> : null}
      <ReloadNotice outcome={conflict ? null : reloaded} />
      <TvWriteError error={error} fieldErrors={refusals} placed={placed} />
      <TvWarnings warnings={warnings} />
      {needsResave && !conflict ? (
        <p role="status" className="border-warning/40 bg-warning/10 rounded-xl border p-3 text-sm">
          {t("web.admin.tv.builder.plays.needsResave")}
        </p>
      ) : null}

      <ChannelIdentityPanel
        details={details}
        onChange={editDetails}
        logo={logo}
        onLogoChange={(next) => {
          clearFieldError("image");
          setLogo(next);
        }}
        storedLogoUrl={channel?.logo_url}
        numberUse={numberUse}
        savedNumber={channel?.number}
        errors={{ name: nameError || undefined, guideMin: guideMinError || undefined }}
        refusals={imageRefusalIsLogo ? refusals : { ...refusals, image: "" }}
        guideMinShown={guideMinShown}
        ids={ids}
        disabled={locked}
      >
        <ChannelPlaysPanel
          draft={rule}
          onChange={editRule}
          channelId={channel?.id}
          // Switched on, with files found for it, and past its start.
          airing={
            channel !== undefined &&
            channel.enabled &&
            Boolean(channel.schedule.candidate_count) &&
            Date.parse(channel.schedule_rule?.anchor_at ?? "") <= openedAt
          }
          stored={stored}
          firstSeed={firstSeed}
          guideMinSeconds={parseGuideMin(details.guideMin) ?? 0}
          channel={{ ...shown, number: details.number.trim(), kind: details.programKind }}
          libraries={video}
          goneLibraries={goneLibraries}
          allLibrariesGone={allLibrariesGone}
          collections={collections}
          listsFirst={start.listsFirst}
          refusals={
            emptiedRule
              ? { sources: t("web.admin.tv.builder.save.needsPick"), ...refusals }
              : refusals
          }
          ids={ids}
          disabled={locked}
        />

        <ChannelCollectionsPanel
          value={memberships}
          onChange={(ids) => {
            clearFieldError("collection_ids");
            setMemberships(ids);
          }}
          collections={tvCollections.data}
          loading={tvCollections.isLoading}
          failed={tvCollections.isError}
          disabled={locked}
          error={refusals.collection_ids}
        />
      </ChannelIdentityPanel>
      {active && channel ? (
        <ChannelAccessPanel channel={channel} collections={tvCollections.data} />
      ) : null}
      <OnScreenLogoPanel
        logo={details.screenLogo}
        onChange={(screenLogo) => {
          clearFieldError(SCREEN_LOGO_FIELD);
          setDetails({ ...details, screenLogo });
        }}
        url={logoPreviewUrl(screenImage, channel?.on_screen_logo_url) ?? shown.logo_url}
        image={screenImage}
        storedImage={channel?.on_screen_logo_url}
        imageRefusal={imageRefusalIsLogo ? undefined : refusals.image}
        chooseId={ids.screenLogo}
        onImageChange={(next) => {
          clearFieldError("image");
          setScreenImage(next);
        }}
        refusal={Object.entries(refusals).find(([key]) => SCREEN_LOGO_FIELD.test(key))?.[1]}
        disabled={locked}
      />
      {channel ? (
        <SaveBar
          placement="page"
          dirtyCount={changedParts.length}
          visible={dirty && !deleted}
          isSaving={locked}
          saveLabel={error ? t("common.tryAgain") : t("common.save")}
          canSave={!conflict}
          label={t("web.admin.tv.builder.save.label")}
          onSave={save}
          onDiscard={() => {
            asked.current += 1;
            resetTo(channel);
            clearError();
            topRef.current?.focus();
          }}
          message={
            conflict ? (
              t("web.admin.tv.builder.save.afterReload")
            ) : (
              <>
                {t("web.admin.tv.builder.save.unsaved", { parts: joinList(changedParts) })}
                {blocked ? (
                  <span className="text-muted-foreground font-normal max-sm:block sm:ms-3">
                    {blocked.text}
                  </span>
                ) : null}
              </>
            )
          }
        />
      ) : (
        <SaveBar
          placement="page"
          dirtyCount={0}
          visible
          tone="idle"
          isSaving={busy}
          saveLabel={t("web.admin.tv.channels.create.submit")}
          discardLabel={t("common.cancel")}
          label={t("web.admin.tv.builder.save.label")}
          onSave={save}
          onDiscard={() => navigate(LIST)}
          message={
            <>
              {/* An untouched draft on a phone says only what is needed. */}
              <span className={cn(drafted.length === 0 && "max-sm:sr-only")}>
                {drafted.length > 0
                  ? t("web.admin.tv.builder.save.unsaved", { parts: joinList(drafted) })
                  : t("web.admin.tv.builder.save.notCreated")}
              </span>
              <span
                className={cn(
                  "text-muted-foreground font-normal sm:ms-3",
                  drafted.length > 0 && "max-sm:block",
                )}
              >
                {!details.name.trim() && selectsNothing(rule)
                  ? t("web.admin.tv.builder.save.needsBoth")
                  : blocked
                    ? blocked.text
                    : selectsNothing(rule)
                      ? t("web.admin.tv.builder.save.nothingToPlay")
                      : t("web.admin.tv.builder.save.ready")}
              </span>
            </>
          }
        />
      )}

      {onAir ? (
        <OnAirDialog
          {...onAir}
          onClose={() => setOnAir(null)}
          onSave={(replace) => {
            setOnAir(null);
            // What stops a save can have turned up while the question was open.
            if (blocked) void save();
            else void write(replace ? onAir.program.id : undefined);
          }}
        />
      ) : null}
      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={(open) => {
          // Confirming keeps the dialog open while the delete runs, so a
          // refusal is said here and a second press finds the button off.
          if (deletion.running.current) return;
          setConfirmDelete(open);
          if (!open) setDeleteError(null);
        }}
        title={t("web.admin.tv.channels.deleteTitle", { name: channel?.name ?? "" })}
        description={t("web.admin.tv.builder.deleteDescription")}
        confirmLabel={t("web.admin.tv.channels.delete")}
        variant="destructive"
        irreversible
        isPending={deletion.pending || deleted}
        error={deleteError}
        className={TOUCH_TARGETS}
        onConfirm={() => void remove()}
      />
    </div>
  );
}
