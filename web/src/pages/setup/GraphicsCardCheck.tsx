import { Check, Copy } from "lucide-react";
import { useRef, useState, type ReactNode } from "react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import type { useHWAccelDetection } from "@/hooks/queries/admin/system";
import { useT, type MessageKey } from "@/i18n";
import { copyTextToClipboard } from "@/lib/clipboard";
import type { BlockedAccess, GraphicsCard } from "@/pages/admin-settings/playbackSettings.utils";
import { SETTINGS_BUTTON } from "@/pages/admin-settings/SettingField";

const GUIDE = "https://siloserver.org/docs/playback#give-the-container-access-to-your-gpu";
const NVIDIA_TOOLKIT =
  "https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html";

// As they stand in the docker-compose.yml Silo ships, indentation included.
const COMPOSE_DEVICE = `    devices:
      - /dev/dri:/dev/dri`;
const COMPOSE_NVIDIA = `    deploy:
      resources:
        reservations:
          devices:
            - driver: nvidia
              count: \${NVIDIA_GPU_COUNT:-1}
              capabilities: [gpu, compute, utility, video]`;
const COMPOSE_UP = "docker compose up -d";

const MIN_CHECK_MS = 700;

const BLOCKED_BODY: Record<BlockedAccess, MessageKey> = {
  not_shared: "web.setup.playback.gpu.notSharedBody",
  no_permission: "web.setup.playback.gpu.noPermissionBody",
  no_driver: "web.setup.playback.gpu.noDriverBody",
};

function DocsLink({ href, children }: { href: string; children: ReactNode }) {
  return (
    <a
      href={href}
      target="_blank"
      rel="noreferrer"
      className="text-foreground underline underline-offset-2"
    >
      {children}
    </a>
  );
}

function Code({ text, wrap }: { text: string; wrap?: boolean }) {
  const t = useT();
  const block = useRef<HTMLPreElement>(null);
  return (
    <div className="setup-code" data-wrap={wrap || undefined} dir="ltr">
      <pre ref={block} tabIndex={0}>
        {text}
      </pre>
      <Button
        type="button"
        variant="ghost"
        size="icon-sm"
        aria-label={t("web.admin.nodes.addMac.copy")}
        onClick={() =>
          void copyTextToClipboard(text).then(
            () => toast.success(t("web.admin.nodes.addMac.copied")),
            // Selected, so one key press still copies it.
            () => block.current && window.getSelection()?.selectAllChildren(block.current),
          )
        }
      >
        <Copy aria-hidden="true" />
      </Button>
    </div>
  );
}

/** What to change so a container gets a card its machine already has. */
function ShareSteps({ nvidia }: { nvidia: boolean }) {
  const t = useT();
  return (
    <ol className="setup-steps">
      {nvidia ? (
        <li>
          {t("web.setup.playback.gpu.stepToolkit", {
            link: (chunks) => <DocsLink href={NVIDIA_TOOLKIT}>{chunks}</DocsLink>,
          })}
        </li>
      ) : null}
      <li>
        {t("web.setup.playback.gpu.stepCompose")}
        <Code text={nvidia ? COMPOSE_NVIDIA : COMPOSE_DEVICE} />
      </li>
      <li>
        {t("web.setup.playback.gpu.stepRestart")}
        <Code text={COMPOSE_UP} />
      </li>
      <li>{t("web.setup.playback.gpu.stepWait")}</li>
    </ol>
  );
}

/** Says what the server's own test found, and how to fix a card Silo can't use. */
export function GraphicsCardCheck({
  check,
  card,
  env,
}: {
  check: ReturnType<typeof useHWAccelDetection>;
  /** Left out until the first answer. */
  card: GraphicsCard | undefined;
  /** The environment variable that sets hardware acceleration, if one does. */
  env: string | undefined;
}) {
  const t = useT();
  const [showError, setShowError] = useState(false);
  const [asking, setAsking] = useState(false);
  const state = card?.state ?? (check.isError ? "unknown" : "checking");

  /** Stays busy long enough to see, since the answer is often the same at once. */
  async function checkAgain() {
    setAsking(true);
    await Promise.all([
      check.refetch(),
      new Promise((done) => window.setTimeout(done, MIN_CHECK_MS)),
    ]);
    setAsking(false);
  }

  let title: string | undefined;
  let body: ReactNode;
  if (!card) {
    if (state === "unknown") title = t("web.setup.playback.gpu.unknownTitle");
    else body = t("web.setup.playback.gpu.checking");
  } else if (card.state === "ready") {
    title = card.vendor
      ? t("web.setup.playback.gpu.readyTitle", { vendor: card.vendor })
      : t("web.setup.playback.gpu.readyTitleGeneric");
    body = t("web.setup.playback.gpu.readyBody");
  } else if (card.state === "failed") {
    title = card.vendor
      ? t("web.setup.playback.gpu.failedTitle", { vendor: card.vendor })
      : t("web.setup.playback.gpu.failedTitleGeneric");
    body = t("web.setup.playback.gpu.failedBody");
  } else if (card.state === "blocked") {
    title = t("web.setup.playback.gpu.blockedTitle", { vendor: card.vendor });
    body = t(BLOCKED_BODY[card.access], { vendor: card.vendor });
  } else if (card.state === "decided") {
    title = t("web.setup.playback.gpu.decidedTitle");
    body = env
      ? t("web.admin.settings.fields.managedByEnv", { env })
      : t("web.setup.playback.gpu.decidedBody");
  } else {
    title = t("web.setup.playback.gpu.noneTitle");
    body = t("web.setup.playback.gpu.noneBody", {
      link: (chunks) => <DocsLink href={GUIDE}>{chunks}</DocsLink>,
    });
  }

  const reason = card?.state === "failed" ? card.reason : "";
  const broken = state === "blocked" || state === "failed";
  return (
    <div className="setup-notice" data-tone={broken || state === "unknown" ? "warn" : undefined}>
      {/* Only the news is read out, not the steps under it, each time it changes. */}
      <div role="status" className="setup-notice-news">
        {title ? (
          <h2>
            {state === "ready" ? (
              <Check className="text-success size-5 shrink-0" aria-hidden="true" />
            ) : null}
            {title}
          </h2>
        ) : null}
        {body ? <p>{body}</p> : null}
      </div>
      {card?.state === "blocked" && card.access === "not_shared" ? (
        <ShareSteps nvidia={card.vendor === "NVIDIA"} />
      ) : null}
      {reason && showError ? <Code text={reason} wrap /> : null}
      {["ready", "decided", "checking"].includes(state) ? null : (
        <div className="setup-notice-actions">
          <Button
            type="button"
            size="sm"
            variant="outline"
            className={SETTINGS_BUTTON}
            aria-disabled={asking}
            onClick={() => {
              if (!asking) void checkAgain();
            }}
          >
            {asking ? t("web.setup.playback.gpu.checking") : t("web.setup.media.checkAgain")}
          </Button>
          {reason ? (
            <button
              type="button"
              className="setup-more"
              aria-expanded={showError}
              onClick={() => setShowError((shown) => !shown)}
            >
              {showError
                ? t("web.setup.playback.gpu.errorHide")
                : t("web.setup.playback.gpu.errorShow")}
            </button>
          ) : null}
          {broken ? <DocsLink href={GUIDE}>{t("web.setup.playback.gpu.guide")}</DocsLink> : null}
        </div>
      )}
    </div>
  );
}
