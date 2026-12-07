"use client";

import { useEffect, useMemo, useState } from "react";

import Link from "next/link";
import { usePathname } from "next/navigation";

import { useTranslation } from "react-i18next";
import { useShallow } from "zustand/react/shallow";

import { useWorkbench } from "@/components/enterprise/workbench";
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarHeader,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
} from "@/components/ui/sidebar";
import { APP_CONFIG } from "@/config/app-config";
import { useCurrentUser } from "@/hooks/use-current-user";
import { auth } from "@/lib/auth";
import { ent, type Me, type ProjectBrief, projectPath } from "@/lib/enterprise-api";
import { rewriteOperatorHref, workbenchPath, workbenchProjectFromPath } from "@/lib/workbench-path";
import { getSidebarItems, type NavGroup, type NavMainLinkItem } from "@/navigation/sidebar/sidebar-items";
import { usePreferencesStore } from "@/stores/preferences/preferences-provider";

import { CompanySwitcher } from "./company-switcher";
import { NavMain } from "./nav-main";
import { NavUser } from "./nav-user";

export function AppSidebar({ ...props }: React.ComponentProps<typeof Sidebar>) {
  const { t } = useTranslation();
  const currentUser = useCurrentUser();
  const { sidebarVariant, sidebarCollapsible, isSynced } = usePreferencesStore(
    useShallow((s) => ({
      sidebarVariant: s.sidebarVariant,
      sidebarCollapsible: s.sidebarCollapsible,
      isSynced: s.isSynced,
    })),
  );

  const variant = isSynced ? sidebarVariant : props.variant;
  const collapsible = isSynced ? sidebarCollapsible : props.collapsible;
  const path = usePathname();
  const bench = useWorkbench();
  const workbenchProject = workbenchProjectFromPath(path);
  const { enterpriseOn, items: enterpriseNav } = useEnterpriseNav(workbenchProject);
  let home = "/function/tasks";
  if (enterpriseOn) home = "/enterprise";
  if (workbenchProject) home = workbenchPath(workbenchProject, "tasks");
  let navItems = getSidebarItems(t);
  if (enterpriseOn) navItems = enterpriseNav ?? [{ id: 1, label: "企业", items: [] }];
  if (workbenchProject) navItems = enterpriseNav ?? [{ id: 1, label: "工作台", items: [] }];

  return (
    <Sidebar {...props} variant={variant} collapsible={collapsible}>
      <SidebarHeader>
        <SidebarMenu>
          <SidebarMenuItem>
            <SidebarMenuButton asChild>
              <Link prefetch={false} href={home}>
                {/* eslint-disable-next-line @next/next/no-img-element */}
                <img src="/logo.png" alt="ARTEX" width={40} height={40} className="shrink-0" />
                <span className="font-semibold text-base">{APP_CONFIG.name}</span>
              </Link>
            </SidebarMenuButton>
          </SidebarMenuItem>
        </SidebarMenu>
      </SidebarHeader>
      {path.startsWith("/enterprise") || workbenchProject ? null : <CompanySwitcher />}
      <SidebarContent>
        {bench?.active && (
          <p className="px-3 pb-1 text-xs text-muted-foreground">
            {bench.project_name ? `${bench.project_name} · ` : ""}
            {bench.name} · {bench.post_label}
          </p>
        )}
        <NavMain items={navItems} />
        {/* <NavDocuments items={data.documents} /> */}
        {/* <NavSecondary items={data.navSecondary} className="mt-auto" /> */}
      </SidebarContent>
      <SidebarFooter>
        <NavUser user={currentUser} />
      </SidebarFooter>
    </Sidebar>
  );
}

// /me 每会话只取一次；菜单随路由/语言在渲染期重算，不再每次导航重 fetch（P7）。
function useEnterpriseNav(workbenchProject: string): { enterpriseOn: boolean; items: NavGroup[] | null } {
  const { t } = useTranslation();
  const path = usePathname();
  const [enterpriseOn, setEnterpriseOn] = useState(false);
  const [me, setMe] = useState<Me | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    const on = auth.hasEnterpriseSession();
    setEnterpriseOn(on);
    if (!on) return;
    let alive = true;
    ent<Me>("/me")
      .then((value) => {
        if (alive) setMe(value);
      })
      .catch(() => {
        if (alive) setFailed(true);
      });
    return () => {
      alive = false;
    };
  }, []);
  const items = useMemo(() => {
    if (!enterpriseOn) return null;
    if (failed)
      return [{ id: 1, label: "企业", items: [{ id: "enterprise-home", title: "企业首页", url: "/enterprise" }] }];
    if (!me) return null;
    if (me.gate !== "ready") return [{ id: 1, label: me.name || "企业", items: [] }];
    if (workbenchProject) {
      const member = me.projects.find((item) => item.id === workbenchProject);
      return workbenchGroups(t, me, member);
    }
    const routeId = path.match(/^\/enterprise\/p\/([^/]+)/)?.[1] ?? "";
    const member = me.projects.find((item) => item.id === routeId);
    const links: NavMainLinkItem[] = [{ id: "enterprise-home", title: "企业首页", url: "/enterprise" }];
    if (me.projects.some((item) => item.post === "leader")) {
      links[0] = { id: "conclusions", title: "报告与结论", url: "/enterprise/conclusions" };
    }
    if (me.projects.some((item) => item.post === "reviewer") && !me.projects.some((item) => item.post === "leader")) {
      links[0] = { id: "review-todos", title: "待复核", url: "/enterprise/todos" };
    }
    if (me.platform) links.push({ id: "enterprise-admin", title: "平台管理", url: "/enterprise/admin" });
    if (!member && me.projects.length === 0 && !me.platform) {
      links[0] = { id: "enterprise-home", title: "请求加入", url: "/enterprise" };
    }
    const groups: NavGroup[] = [{ id: 1, label: me.platform && !member ? "平台管理" : "企业", items: links }];
    if (member && member.post !== "employee") {
      groups.push({ id: 2, label: member.name, items: projectLinks(member) });
    }
    const others = me.projects.filter((item) => item.id !== member?.id);
    if (others.length > 0) {
      groups.push({
        id: 3,
        label: "切换项目",
        items: others.map((item) => ({
          id: `project-${item.id}`,
          title: item.name,
          url: item.post === "employee" ? workbenchPath(item.id, "tasks") : projectPath(item.id),
        })),
      });
    }
    return groups;
  }, [enterpriseOn, failed, me, path, workbenchProject, t]);
  return { enterpriseOn: enterpriseOn || path.startsWith("/enterprise") || workbenchProject !== "", items };
}

function workbenchGroups(t: (key: string) => string, me: Me, member?: ProjectBrief): NavGroup[] {
  const features = getSidebarItems(t)[0];
  const items: NavMainLinkItem[] = features.items.flatMap((item) =>
    "url" in item && member ? [{ ...item, url: rewriteOperatorHref(item.url, member.id) }] : [],
  );
  if (me.platform) items.push({ id: "enterprise-admin", title: "平台管理", url: "/enterprise/admin" });
  if (member?.role === "owner") {
    items.push({ id: "project-members", title: "成员与职责", url: projectPath(member.id, "members") });
  }
  if (member && (member.role === "owner" || member.duties.includes("audit"))) {
    items.push({ id: "project-audit", title: "项目审计", url: projectPath(member.id, "audit") });
  }
  if (member) items.push({ id: "project-reports", title: "报告", url: projectPath(member.id, "reports") });
  const groups: NavGroup[] = [{ id: 1, label: member?.name || "工作台", items }];
  const others = me.projects.filter((item) => item.id !== member?.id);
  if (others.length > 0) {
    groups.push({
      id: 2,
      label: "切换项目",
      items: others.map((item) => ({
        id: `project-${item.id}`,
        title: item.name,
        url: item.post === "employee" ? workbenchPath(item.id, "tasks") : projectPath(item.id),
      })),
    });
  }
  return groups;
}

function projectLinks(project: ProjectBrief): NavMainLinkItem[] {
  const links: NavMainLinkItem[] = [
    { id: "project-home", title: "项目首页", url: projectPath(project.id) },
    { id: "project-tasks", title: "任务", url: projectPath(project.id, "tasks") },
    { id: "project-findings", title: "发现", url: projectPath(project.id, "findings") },
    { id: "project-assets", title: "资产", url: projectPath(project.id, "assets") },
    { id: "project-reports", title: "报告", url: projectPath(project.id, "reports") },
    { id: "project-todos", title: "待办", url: projectPath(project.id, "todos") },
  ];
  if (project.role === "owner") {
    links.push({ id: "project-members", title: "成员与职责", url: projectPath(project.id, "members") });
  }
  if (project.role === "owner" || project.duties.includes("audit")) {
    links.push({ id: "project-audit", title: "项目审计", url: projectPath(project.id, "audit") });
  }
  return links;
}
