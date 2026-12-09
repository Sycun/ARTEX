"use client";

import * as React from "react";

import { RefreshCwIcon, ShieldCheckIcon } from "lucide-react";
import { useTranslation } from "react-i18next";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { api, type TaskEgressView } from "@/lib/api";
import {
  egressEntryKey,
  egressRecentLimit,
  newestFirstEgressEntries,
  olderEgressEntriesHidden,
} from "@/lib/task-egress-view";

const SCOPE_ERROR_LABEL = "The task scope could not be read; see the server log.";

function egressDecisionVariant(decision: string) {
  if (decision === "deny") return "destructive" as const;
  if (decision === "error") return "secondary" as const;
  return "default" as const;
}

function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return "—";
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

// TaskEgressCard shows the allowlist the per-task proxy enforces and its recent decisions.
export function TaskEgressCard({ taskId }: { taskId: string }) {
  const { t, i18n } = useTranslation();
  const [view, setView] = React.useState<TaskEgressView | null>(null);
  const [err, setErr] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const taskIdRef = React.useRef(taskId);
  taskIdRef.current = taskId;
  const requestRef = React.useRef(0);

  const load = React.useCallback(async () => {
    const request = ++requestRef.current;
    setBusy(true);
    setErr("");
    try {
      const next = await api.taskEgress(taskId);
      if (taskIdRef.current !== taskId || requestRef.current !== request) return;
      setView(next);
    } catch (e) {
      if (taskIdRef.current !== taskId || requestRef.current !== request) return;
      setErr((e as Error).message);
    } finally {
      if (taskIdRef.current === taskId && requestRef.current === request) setBusy(false);
    }
  }, [taskId]);

  React.useEffect(() => {
    setView(null);
    void load();
  }, [load]);

  if (!view && !err) return null;

  const domains = view?.domains ?? [];
  const cidrs = view?.cidrs ?? [];
  const allowRuleCount = view?.allow_rule_count ?? 0;
  const allEntries = view?.entries ?? [];
  const recent = newestFirstEgressEntries(allEntries, egressRecentLimit);
  const olderHidden = olderEgressEntriesHidden(allEntries.length, recent.length, Boolean(view?.entries_truncated));
  const mode = view?.sandbox_mode || "off";
  const enforced = mode === "required";
  const scopeError =
    view?.scope_error === SCOPE_ERROR_LABEL ? t("egress.scopeError") : view?.scope_error;

  return (
    <Card>
      <CardHeader className="flex-row items-center justify-between gap-2 space-y-0">
        <CardTitle className="flex items-center gap-2 text-base">
          <ShieldCheckIcon className="size-4 text-emerald-500" /> {t("egress.title")}
          {view?.sandbox_mode ? <Badge variant="secondary">{view.sandbox_mode}</Badge> : null}
        </CardTitle>
        <Button size="icon-xs" variant="ghost" aria-label={t("egress.refresh")} disabled={busy} onClick={() => void load()}>
          <RefreshCwIcon className={busy ? "animate-spin" : undefined} />
        </Button>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {err ? <p className="text-xs text-red-500">{err}</p> : null}
        {scopeError ? <p className="text-xs text-amber-600 dark:text-amber-400">{scopeError}</p> : null}

        <div className="flex flex-col gap-1.5">
          <div className="text-muted-foreground text-xs">{t("egress.allowlist")}</div>
          {domains.length + cidrs.length > 0 ? (
            <div className="flex flex-wrap gap-1">
              {[...domains, ...cidrs].map((value) => (
                <Badge key={value} variant="outline" className="font-mono">
                  {value}
                </Badge>
              ))}
            </div>
          ) : enforced ? (
            <p className="text-xs text-amber-600 dark:text-amber-400">{t("egress.emptyRequired")}</p>
          ) : (
            <p className="text-muted-foreground text-xs">{t("egress.notEnforced", { mode })}</p>
          )}
          {allowRuleCount > 0 ? (
            <p className="text-muted-foreground text-xs">{t("egress.allowRules", { count: allowRuleCount })}</p>
          ) : null}
        </div>

        <div className="text-muted-foreground text-xs">
          {view?.audit_written ? (
            <span>
              {formatBytes(view.audit_size)} ·{" "}
              {view.audit_mtime
                ? new Date(view.audit_mtime).toLocaleString(i18n.language === "en" ? "en" : "zh-CN")
                : "—"}{" "}
              · {t("egress.audit")}
            </span>
          ) : (
            <span>{t("egress.auditMissing")}</span>
          )}
        </div>

        {recent.length > 0 ? (
          <div className="flex flex-col gap-1">
            {recent.map((entry, i) => (
              <div key={egressEntryKey(i, entry)} className="flex items-center gap-2 rounded-md border px-2 py-1 text-xs">
                <span className="min-w-0 flex-1 truncate font-mono">
                  {entry.host}:{entry.port}
                </span>
                <Badge variant={egressDecisionVariant(entry.decision)}>{entry.decision}</Badge>
                <span className="truncate font-mono text-muted-foreground">{entry.resolved_ip}</span>
                <span className="shrink-0 text-muted-foreground">
                  {entry.ts ? new Date(entry.ts).toLocaleString(i18n.language === "en" ? "en" : "zh-CN") : "—"}
                </span>
              </div>
            ))}
          </div>
        ) : (
          <p className="text-muted-foreground text-xs">{t("egress.none")}</p>
        )}
        {olderHidden ? <p className="text-muted-foreground text-xs">{t("egress.older")}</p> : null}
      </CardContent>
    </Card>
  );
}
