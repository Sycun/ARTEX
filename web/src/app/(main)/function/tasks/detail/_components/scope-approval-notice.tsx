"use client";

import { useEffect, useRef, useState } from "react";

import { ShieldAlertIcon } from "lucide-react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { api } from "@/lib/api";
import { setVisibleInterval } from "@/lib/polling";
import { pendingScopeApprovals, type ScopeApproval } from "@/lib/scope-approval";
import type { TaskScopeRow } from "@/lib/types";

// ScopeApprovalNotice is the task-detail half of the single posture strip.
// It stays quiet when every egress-relevant row is already approved.
export function ScopeApprovalNotice({ taskId, framed = false }: { taskId: string | null; framed?: boolean }) {
  const { t } = useTranslation();
  const [rows, setRows] = useState<TaskScopeRow[] | null>(null);
  const [busy, setBusy] = useState(false);
  const loadedTaskID = useRef<string | null>(null);

  useEffect(() => {
    if (!taskId) {
      setRows(null);
      return;
    }
    let live = true;
    if (loadedTaskID.current !== taskId) {
      loadedTaskID.current = taskId;
      setRows(null);
    }
    const load = () => {
      api
        .taskScope(taskId)
        .then((result) => {
          if (live) setRows(Array.isArray(result.scope) ? result.scope : []);
        })
        .catch(() => {
          if (live) setRows([]);
        });
    };
    void load();
    const stop = setVisibleInterval(load, 15_000);
    return () => {
      live = false;
      stop();
    };
  }, [taskId]);

  const pending = taskId && rows ? pendingScopeApprovals(rows, taskId) : [];
  if (!taskId || pending.length === 0) return null;

  const approve = async (targets: ScopeApproval[]) => {
    setBusy(true);
    try {
      for (const target of targets) await api.addTaskScope(taskId, target.kind, target.value);
      toast.success(t("posture.scopeApproved"));
    } catch {
      toast.error(t("posture.scopeApproveFailed"));
    } finally {
      await api.taskScope(taskId).then(
        (result) => setRows(Array.isArray(result.scope) ? result.scope : []),
        () => undefined,
      );
      setBusy(false);
    }
  };

  const body = (
    <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
      <ShieldAlertIcon className="size-3.5 shrink-0" />
      <span className="font-semibold">{t("posture.scopeTitle")}</span>
      <span>{t("posture.scopeBody", { count: pending.length })}</span>
      <div className="flex max-h-24 min-w-0 flex-wrap items-center gap-1 overflow-y-auto">
        {pending.map((target) => (
          <span
            key={target.key}
            className="inline-flex items-center gap-1 rounded-md border border-amber-500/40 bg-background/60 py-0.5 pr-0.5 pl-1.5"
          >
            <span className="font-mono">{target.label}</span>
            <Button
              size="xs"
              variant="outline"
              disabled={busy}
              aria-label={t("posture.scopeApproveOne", { value: target.label })}
              onClick={() => void approve([target])}
            >
              {t("posture.scopeApprove")}
            </Button>
          </span>
        ))}
      </div>
      {pending.length > 1 && (
        <Button size="xs" disabled={busy} onClick={() => void approve(pending)}>
          {t("posture.scopeApproveAll")}
        </Button>
      )}
    </div>
  );
  if (!framed) return body;
  return (
    <div
      role="alert"
      className="border-amber-500/40 border-b bg-amber-500/10 px-4 py-1 text-amber-900 text-xs dark:text-amber-200"
    >
      {body}
    </div>
  );
}
