import { Plus, Trash2 } from "lucide-react";

import type { NodePathMapping } from "@/api/types";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { useT } from "@/i18n";

import {
  isIncompleteNodePathMapping,
  newNodePathMappingDraft,
  type NodePathMappingDraft,
} from "./nodePathMappingDrafts";

/** Example paths; paths, not text. */
const SERVER_PLACEHOLDER = "/mnt/media";
const NODE_PLACEHOLDER = "/Volumes/media";

/**
 * Library folders of a transcode node that mounts the library somewhere other
 * than the server does, such as a Mac that mounts the library's SMB share
 * under /Volumes. `missingNodePaths` and `deniedNodePaths` are the stored node
 * folders the node reported, at its last health check, it cannot see or may
 * not read.
 */
export function NodePathMappings({
  rows,
  onChange,
  libraryPaths,
  missingNodePaths,
  deniedNodePaths,
}: {
  rows: NodePathMappingDraft[];
  onChange: (next: NodePathMappingDraft[]) => void;
  libraryPaths: readonly string[];
  missingNodePaths: ReadonlySet<string>;
  deniedNodePaths: ReadonlySet<string>;
}) {
  const t = useT();
  const update = (index: number, patch: Partial<NodePathMapping>) =>
    onChange(rows.map((row, i) => (i === index ? { ...row, ...patch } : row)));
  const incomplete = rows.some(isIncompleteNodePathMapping);
  const suggestions = [...new Set(libraryPaths)].sort();

  return (
    <div className="space-y-3">
      <div className="space-y-1">
        <Label>{t("web.admin.nodes.form.pathMappings.heading")}</Label>
        <p className="text-muted-foreground text-sm">
          {t("web.admin.nodes.form.pathMappings.help")}
        </p>
      </div>

      {suggestions.length > 0 && (
        <datalist id="node-path-mapping-library-folders">
          {suggestions.map((path) => (
            <option key={path} value={path} />
          ))}
        </datalist>
      )}

      {rows.length > 0 && (
        <div className="space-y-2">
          {rows.map((row, index) => {
            const missing = missingNodePaths.has(row.node_path.trim());
            const denied = deniedNodePaths.has(row.node_path.trim());
            return (
              <div key={row.id} className="space-y-2 rounded-md border p-3">
                {/* Stacked, not side by side: library paths are long, and a
                    node dialog is narrow. */}
                <div className="flex items-start gap-2">
                  <div className="min-w-0 flex-1 space-y-2">
                    <div className="space-y-1">
                      <Label htmlFor={`${row.id}-server`} className="text-muted-foreground text-xs">
                        {t("web.admin.nodes.form.pathMappings.serverLabel")}
                      </Label>
                      <Input
                        id={`${row.id}-server`}
                        dir="ltr"
                        list={
                          suggestions.length > 0 ? "node-path-mapping-library-folders" : undefined
                        }
                        placeholder={SERVER_PLACEHOLDER}
                        className="font-mono text-xs"
                        value={row.server_path}
                        aria-invalid={isIncompleteNodePathMapping(row)}
                        onChange={(e) => update(index, { server_path: e.target.value })}
                      />
                    </div>
                    <div className="space-y-1">
                      <Label htmlFor={`${row.id}-node`} className="text-muted-foreground text-xs">
                        {t("web.admin.nodes.form.pathMappings.nodeLabel")}
                      </Label>
                      <Input
                        id={`${row.id}-node`}
                        dir="ltr"
                        placeholder={NODE_PLACEHOLDER}
                        className="font-mono text-xs"
                        value={row.node_path}
                        aria-invalid={isIncompleteNodePathMapping(row) || missing || denied}
                        onChange={(e) => update(index, { node_path: e.target.value })}
                      />
                    </div>
                  </div>
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon-sm"
                    aria-label={t("web.admin.nodes.form.pathMappings.removeAria", {
                      index: index + 1,
                    })}
                    className="mt-5"
                    onClick={() => onChange(rows.filter((_, i) => i !== index))}
                  >
                    <Trash2 className="text-destructive" />
                  </Button>
                </div>
                {missing && (
                  <p className="text-warning-label text-xs">
                    {t("web.admin.nodes.form.pathMappings.missing")}
                  </p>
                )}
                {denied && (
                  <p className="text-warning-label text-xs">
                    {t("web.admin.nodes.form.pathMappings.denied")}
                  </p>
                )}
              </div>
            );
          })}
        </div>
      )}

      {incomplete && (
        <p className="text-destructive text-xs">
          {t("web.admin.nodes.form.pathMappings.incomplete")}
        </p>
      )}

      <Button
        type="button"
        variant="outline"
        size="sm"
        onClick={() => onChange([...rows, newNodePathMappingDraft()])}
      >
        <Plus />
        {t("web.admin.nodes.form.pathMappings.add")}
      </Button>
    </div>
  );
}
