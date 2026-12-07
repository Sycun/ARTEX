"use client";

import { useEffect } from "react";

import { usePathname } from "next/navigation";

import { employeeWorkbenchTarget } from "@/components/enterprise/workbench-scope";
import { auth } from "@/lib/auth";
import { ent, type Me, useEntParams } from "@/lib/enterprise-api";

export function ProjectScope({ children }: { children: React.ReactNode }) {
  const path = usePathname() || "";
  const params = useEntParams<{ projectId?: string }>();
  useEffect(() => {
    const target = employeeWorkbenchTarget(path);
    if (!target || !params.projectId || !auth.hasEnterpriseSession()) return;
    let alive = true;
    ent<Me>("/me")
      .then((me) => {
        if (!alive) return;
        const member = me.projects.find((item) => item.id === params.projectId);
        if (member?.post === "employee") window.location.replace(target);
      })
      .catch(() => undefined);
    return () => {
      alive = false;
    };
  }, [path, params.projectId]);
  return children;
}
