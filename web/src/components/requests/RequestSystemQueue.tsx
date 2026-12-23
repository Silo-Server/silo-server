import { useId, useState } from "react";
import { RequestRecordList } from "@/components/requests/RequestRecordList";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useT } from "@/i18n";

type QueueView = "queue" | "all";

/**
 * Other people's requests while a plugin runs them: what waits for a decision,
 * or everything. Show it only to someone whose status lists media types in
 * `approves`; the server refuses both views to anyone else.
 */
export function RequestSystemQueue({ linkTitles = true }: { linkTitles?: boolean }) {
  const t = useT();
  const introID = useId();
  const [view, setView] = useState<QueueView>("queue");
  return (
    <Tabs value={view} onValueChange={(next) => setView(next as QueueView)} className="gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p id={introID} className="text-muted-foreground text-sm">
          {t(view === "queue" ? "web.requests.system.queueIntro" : "web.requests.system.allIntro")}
        </p>
        <TabsList aria-label={t("web.requests.system.show")} className="h-auto flex-wrap">
          <TabsTrigger value="queue">{t("web.requests.system.viewWaiting")}</TabsTrigger>
          <TabsTrigger value="all">{t("web.requests.system.viewAll")}</TabsTrigger>
        </TabsList>
      </div>
      {(["queue", "all"] as const).map((one) => (
        <TabsContent key={one} value={one} aria-describedby={introID}>
          <RequestRecordList
            view={one}
            linkTitles={linkTitles}
            loadFailed={t("web.requests.system.queueFailed")}
            empty={
              <p className="text-muted-foreground py-16 text-center text-sm">
                {t(
                  one === "queue"
                    ? "web.requests.system.queueEmpty"
                    : "web.requests.system.allEmpty",
                )}
              </p>
            }
          />
        </TabsContent>
      ))}
    </Tabs>
  );
}
