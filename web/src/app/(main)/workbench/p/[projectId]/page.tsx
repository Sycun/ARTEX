"use client";

import { useEffect } from "react";

import { useEntParams } from "@/lib/enterprise-api";
import { workbenchPath } from "@/lib/workbench-path";

// 裸项目地址没有内容页：统一进该项目工作台的任务列表（P6）。
export default function WorkbenchProjectRoot() {
  const params = useEntParams<{ projectId?: string }>();
  useEffect(() => {
    if (params.projectId) window.location.replace(workbenchPath(params.projectId, "tasks"));
  }, [params.projectId]);
  return null;
}