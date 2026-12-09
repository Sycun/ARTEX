"use client";

import { useEffect, useState } from "react";

import Link from "next/link";
import { usePathname } from "next/navigation";

import { useTranslation } from "react-i18next";

import { api, TARGET_GATE_POSTURE_REFRESH_EVENT } from "@/lib/api";
import { setVisibleInterval } from "@/lib/polling";
import { createPostureRefresher } from "@/lib/target-gate-posture";

import { ScopeApprovalNotice } from "../function/tasks/detail/_components/scope-approval-notice";

function taskDetailId(pathname: string): string | null {
  let path = pathname;
  try {
    path = decodeURIComponent(pathname);
  } catch {
    path = pathname;
  }
  const match = path.replace(/\/+$/, "").match(/^\/function\/tasks\/(\d+)$/);
  return match ? match[1] : null;
}

type Posture = { kind: "loading" } | { kind: "unavailable" } | { kind: "ready"; ungated: number; optedOut: number };

// A gate change is a security decision. Read the committed DB state instead of
// reusing the startup warning, and keep a failed read visibly unknown.
export function TargetGatePostureBanner() {
  const { t } = useTranslation();
  const taskId = taskDetailId(usePathname() || "");
  const [posture, setPosture] = useState<Posture>({ kind: "loading" });

  useEffect(() => {
    const refresher = createPostureRefresher(
      (signal) => api.targetGatePosture(signal),
      (result) => {
        if (
          !Number.isSafeInteger(result.ungated_unfinished_tasks) ||
          !Number.isSafeInteger(result.explicit_opt_out_tasks) ||
          result.ungated_unfinished_tasks < 0 ||
          result.explicit_opt_out_tasks < 0 ||
          result.explicit_opt_out_tasks > result.ungated_unfinished_tasks
        ) {
          setPosture({ kind: "unavailable" });
          return;
        }
        setPosture({
          kind: "ready",
          ungated: result.ungated_unfinished_tasks,
          optedOut: result.explicit_opt_out_tasks,
        });
      },
      () => setPosture({ kind: "unavailable" }),
    );

    void refresher.refresh();
    const stop = setVisibleInterval(refresher.refresh, 15_000);
    window.addEventListener("focus", refresher.refresh);
    window.addEventListener(TARGET_GATE_POSTURE_REFRESH_EVENT, refresher.refresh);
    return () => {
      refresher.dispose();
      stop();
      window.removeEventListener("focus", refresher.refresh);
      window.removeEventListener(TARGET_GATE_POSTURE_REFRESH_EVENT, refresher.refresh);
    };
  }, []);

  const gateVisible = posture.kind === "unavailable" || (posture.kind === "ready" && posture.ungated > 0);
  // One strip: target-gate posture and unapproved task scope share a border
  // so a task page does not stack two amber banners. With the gate quiet, the
  // scope notice draws that border itself and renders nothing when approved.
  if (!gateVisible) return <ScopeApprovalNotice taskId={taskId} framed />;

  return (
    <div
      role="alert"
      className="flex shrink-0 flex-col gap-1 border-amber-500/40 border-b bg-amber-500/10 px-4 py-1 text-amber-900 text-xs dark:text-amber-200"
    >
      <div className="flex flex-wrap items-center justify-center gap-x-2">
        <span>
          {posture.kind === "unavailable"
            ? t("posture.targetGateUnavailable")
            : t("posture.targetGateWarning", {
                count: posture.ungated,
                optOut: posture.optedOut,
              })}
        </span>
        <Link prefetch={false} href="/function/tasks" className="font-medium underline underline-offset-2">
          {t("posture.viewTasks")}
        </Link>
      </div>
      <ScopeApprovalNotice taskId={taskId} />
    </div>
  );
}
