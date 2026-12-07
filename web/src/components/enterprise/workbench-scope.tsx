"use client";

import { useEffect, useState } from "react";

import { usePathname } from "next/navigation";

import { Button } from "@/components/ui/button";
import { auth } from "@/lib/auth";
import { ent, type Me } from "@/lib/enterprise-api";
import {
  isLegacyOperatorPath,
  legacyOperatorDestination,
  workbenchPath,
  workbenchProjectFromPath,
} from "@/lib/workbench-path";

// 工作台子树只在岗位核验通过后挂载：
// 1) 静态导出 build 期没有 window，functionHref 只能输出 /function 原地址；
//    先渲染 null、mount 后再挂子树，避免 hydration href 不一致（P1）。
// 2) 子组件的首批请求不会抢在核验/项目解析之前发出（P2 闪错）。
// 3) /me 失败原地重试，不跳 /enterprise，避免与首页自动跳转形成死循环（P2）。
export function WorkbenchScope({ children }: { children: React.ReactNode }) {
  const path = usePathname() || "";
  const projectId = workbenchProjectFromPath(path);
  const [state, setState] = useState<"checking" | "ready" | "error">("checking");
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    if (!auth.hasEnterpriseSession()) {
      window.location.replace("/function/tasks");
      return;
    }
    if (!projectId) {
      window.location.replace("/enterprise/pick");
      return;
    }
    let alive = true;
    setState("checking");
    ent<Me>("/me")
      .then((me) => {
        if (!alive) return;
        const member = me.projects.find((item) => item.id === projectId);
        if (me.gate === "ready" && member?.post === "employee") {
          setState("ready");
          return;
        }
        window.location.replace(governanceHome(me, projectId));
      })
      .catch(() => {
        if (alive) setState("error");
      });
    return () => {
      alive = false;
    };
  }, [projectId, nonce]);
  if (state === "ready") return children;
  if (state === "error")
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-3 p-8">
        <p className="text-sm text-muted-foreground">无法读取项目身份，请重试。</p>
        <Button variant="outline" onClick={() => setNonce((n) => n + 1)}>
          重试
        </Button>
      </div>
    );
  return null;
}

export function LegacyOperatorRedirect() {
  const path = usePathname() || "";
  useEffect(() => {
    if (!auth.hasEnterpriseSession() || !isLegacyOperatorPath(path)) return;
    let alive = true;
    ent<Me>("/me")
      .then((me) => {
        if (!alive) return;
        if (me.gate !== "ready") {
          window.location.replace("/enterprise");
          return;
        }
        const work = me.projects.filter((item) => item.post === "employee");
        const here = path + window.location.search;
        if (work.length === 1) {
          window.location.replace(legacyOperatorDestination(here, work[0].id));
          return;
        }
        if (work.length > 1) {
          window.location.replace(`/enterprise/pick?next=${encodeURIComponent(here)}`);
          return;
        }
        window.location.replace(shellHome(me));
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, [path]);
  return null;
}

export function shellHome(me: Me) {
  if (me.gate !== "ready") return "/enterprise";
  if (me.platform) return "/enterprise/admin";
  if (me.projects.some((item) => item.post === "reviewer")) return "/enterprise/todos";
  if (me.projects.some((item) => item.post === "leader")) return "/enterprise/conclusions";
  const work = me.projects.filter((item) => item.post === "employee");
  if (work.length === 1) return workbenchPath(work[0].id, "tasks");
  if (work.length > 1) return "/enterprise/pick";
  return "/enterprise";
}

export function governanceHome(me: Me, projectId: string) {
  if (me.gate !== "ready") return "/enterprise";
  const member = me.projects.find((item) => item.id === projectId);
  if (me.platform && !member) return "/enterprise/admin";
  if (!member) return shellHome(me);
  if (member.post === "reviewer") return "/enterprise/todos";
  if (member.post === "leader") return "/enterprise/conclusions";
  if (member.post === "employee") return workbenchPath(projectId, "tasks");
  return `/enterprise/p/${member.id}`;
}

const OPERATOR_PAGE = /^\/enterprise\/p\/([^/]+)(?:\/(tasks|findings|assets)(?:\/([^/]+))?)?$/;

export function employeeWorkbenchTarget(pathname: string) {
  const clean = pathname.replace(/\/+$/, "");
  const match = clean.match(OPERATOR_PAGE);
  if (!match) return "";
  const projectId = decodeURIComponent(match[1]);
  if (!projectId || projectId === "_") return "";
  const section = match[2] || "";
  const id = match[3] ? decodeURIComponent(match[3]) : "";
  if (section === "tasks" && id && id !== "_")
    return `${workbenchPath(projectId, "tasks/detail")}?id=${encodeURIComponent(id)}`;
  if (section === "findings" && id && id !== "_")
    return `${workbenchPath(projectId, "findings/detail")}?id=${encodeURIComponent(id)}`;
  if (section === "findings") return workbenchPath(projectId, "findings");
  if (section === "assets") return workbenchPath(projectId, "assets");
  return workbenchPath(projectId, "tasks");
}
