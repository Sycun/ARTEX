"use client";

import * as React from "react";

import Link from "next/link";

import { ExternalLinkIcon, Loader2Icon, RouteIcon } from "lucide-react";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverDescription, PopoverHeader, PopoverTitle, PopoverTrigger } from "@/components/ui/popover";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { localizedError } from "@/i18n/errors";
import { taskMessages } from "@/i18n/task-messages";
import { useLiveTranslation } from "@/i18n/use-live-translation";
import { api } from "@/lib/api";
import type { ProxyPoolEntry, TaskProxyRoute } from "@/lib/types";

export type ProxyRouteMode = "inherit" | "direct" | "pool" | "proxy";

export interface ProxyRouteDraft {
  mode: ProxyRouteMode;
  proxy_pool_id: string;
  proxy_url: string;
}

export const EMPTY_PROXY_ROUTE_DRAFT: ProxyRouteDraft = {
  mode: "inherit",
  proxy_pool_id: "",
  proxy_url: "",
};

export function normalizeProxyMode(mode?: string): ProxyRouteMode {
  switch ((mode ?? "").trim().toLowerCase()) {
    case "direct":
      return "direct";
    case "pool":
      return "pool";
    case "proxy":
      return "proxy";
    default:
      return "inherit";
  }
}

export function formatProxyRouteSummary(
  route: Pick<TaskProxyRoute, "mode" | "proxy_pool_id" | "proxy_url" | "effective_proxy"> | undefined,
  isEn: boolean,
  proxyPool?: ProxyPoolEntry[],
): string {
  const idx = isEn ? 1 : 0;
  const directWord = taskMessages["proxyRoute.direct"][idx];
  const globalWord = taskMessages["proxyRoute.summaryGlobal"][idx];
  const poolWord = taskMessages["proxyRoute.summaryPool"][idx];
  const nodeWord = taskMessages["proxyRoute.summaryNode"][idx];
  const mode = normalizeProxyMode(route?.mode);
  const eff = (route?.effective_proxy ?? "").trim();
  const effLabel = !eff || eff === "direct" ? directWord : eff;
  if (mode === "inherit") {
    return `${globalWord} (${effLabel})`;
  }
  if (mode === "direct") {
    return directWord;
  }
  if (mode === "pool") {
    return eff && eff !== "direct" ? `${poolWord} · ${eff}` : poolWord;
  }
  if (route?.proxy_pool_id) {
    const entry = proxyPool?.find((p) => p.id === route.proxy_pool_id);
    if (entry) {
      return `${nodeWord}: ${entry.name || entry.url}`;
    }
  }
  return effLabel;
}

export function ProxyRouteFields({
  value,
  onChange,
  proxyPool,
  inheritLabel,
  compact = false,
  disabled = false,
  idPrefix = "proxy-route",
}: {
  value: ProxyRouteDraft;
  onChange: (next: ProxyRouteDraft) => void;
  proxyPool: ProxyPoolEntry[];
  inheritLabel?: string;
  compact?: boolean;
  disabled?: boolean;
  idPrefix?: string;
}) {
  const { t } = useLiveTranslation();

  const enabledPoolEntries = React.useMemo(() => proxyPool.filter((p) => p.enabled), [proxyPool]);
  const poolSelection = value.proxy_pool_id ? value.proxy_pool_id : "__custom__";
  const triggerClass = compact ? "h-8 text-xs" : "h-9 text-sm";

  return (
    <div className={compact ? "space-y-2" : "space-y-2.5"}>
      <Select
        value={value.mode}
        disabled={disabled}
        onValueChange={(nextMode) => {
          const mode = normalizeProxyMode(nextMode);
          if (mode === "proxy") {
            const defaultPoolID = value.proxy_pool_id || (enabledPoolEntries[0]?.id ?? "");
            onChange({
              mode,
              proxy_pool_id: value.proxy_url ? "" : defaultPoolID,
              proxy_url: value.proxy_url,
            });
          } else {
            onChange({ mode, proxy_pool_id: "", proxy_url: "" });
          }
        }}
      >
        <SelectTrigger id={`${idPrefix}-mode`} className={triggerClass}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value="inherit">{inheritLabel ?? t("proxyRoute.inheritGlobal")}</SelectItem>
          <SelectItem value="direct">{t("proxyRoute.forceDirect")}</SelectItem>
          <SelectItem value="pool">{t("proxyRoute.poolOption", { count: enabledPoolEntries.length })}</SelectItem>
          <SelectItem value="proxy">{t("proxyRoute.specificOption")}</SelectItem>
        </SelectContent>
      </Select>

      {value.mode === "pool" && enabledPoolEntries.length === 0 ? (
        <p className="text-amber-600 text-[11px] dark:text-amber-400">{t("proxyRoute.emptyPoolWarning")}</p>
      ) : null}

      {value.mode === "proxy" ? (
        <div className={compact ? "space-y-1.5" : "space-y-2"}>
          <Select
            value={poolSelection}
            disabled={disabled}
            onValueChange={(sel) => {
              if (sel === "__custom__") {
                onChange({ mode: "proxy", proxy_pool_id: "", proxy_url: value.proxy_url });
              } else {
                onChange({ mode: "proxy", proxy_pool_id: sel, proxy_url: "" });
              }
            }}
          >
            <SelectTrigger id={`${idPrefix}-node`} className={triggerClass}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="__custom__">{t("proxyRoute.customUrlOption")}</SelectItem>
              {proxyPool.map((p) => (
                <SelectItem key={p.id} value={p.id}>
                  <span className="truncate">
                    {p.name ? `${p.name} (${p.url})` : p.url}
                    {!p.enabled ? t("proxyRoute.disabledSuffix") : ""}
                    {p.egress_ip ? ` · ${p.egress_ip}` : ""}
                  </span>
                </SelectItem>
              ))}
            </SelectContent>
          </Select>

          {poolSelection === "__custom__" ? (
            <Input
              id={`${idPrefix}-url`}
              value={value.proxy_url}
              disabled={disabled}
              onChange={(e) => onChange({ mode: "proxy", proxy_pool_id: "", proxy_url: e.target.value })}
              placeholder={t("proxyRoute.urlPlaceholder")}
              className={compact ? "h-8 font-mono text-xs" : "h-9 font-mono text-xs"}
            />
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

export function ContainerProxyControlSection({
  scope,
  ownerId,
  open,
  onSaved,
}: {
  scope: "task" | "session";
  ownerId: string;
  open: boolean;
  onSaved?: () => void;
}) {
  const { t, liveT } = useLiveTranslation();

  const [loading, setLoading] = React.useState(false);
  const [saving, setSaving] = React.useState(false);
  const [proxyPool, setProxyPool] = React.useState<ProxyPoolEntry[]>([]);
  const [draft, setDraft] = React.useState<ProxyRouteDraft>(EMPTY_PROXY_ROUTE_DRAFT);
  const [savedDraft, setSavedDraft] = React.useState<ProxyRouteDraft>(EMPTY_PROXY_ROUTE_DRAFT);
  const [effectiveProxy, setEffectiveProxy] = React.useState<string>("");
  const [globalProxy, setGlobalProxy] = React.useState<string>("");

  const load = React.useCallback(async () => {
    setLoading(true);
    try {
      const [routeRes, poolRes] = await Promise.all([
        api.proxyRoute(scope, ownerId),
        api.proxyPool().catch(() => ({ entries: [] as ProxyPoolEntry[], active_id: "", switch_log: [] })),
      ]);
      const next: ProxyRouteDraft = {
        mode: normalizeProxyMode(routeRes.mode),
        proxy_pool_id: routeRes.proxy_pool_id ?? "",
        proxy_url: routeRes.proxy_url ?? "",
      };
      setProxyPool(poolRes.entries ?? []);
      setDraft(next);
      setSavedDraft(next);
      setEffectiveProxy(routeRes.effective_proxy || "direct");
      setGlobalProxy(routeRes.global_proxy || "direct");
    } catch {
      // Non-fatal; user can retry or inspect on /system/settings.
    } finally {
      setLoading(false);
    }
  }, [scope, ownerId]);

  React.useEffect(() => {
    if (!open) return;
    void load();
  }, [open, load]);

  const dirty =
    draft.mode !== savedDraft.mode ||
    draft.proxy_pool_id !== savedDraft.proxy_pool_id ||
    draft.proxy_url.trim() !== savedDraft.proxy_url.trim();

  const handleSave = async () => {
    if (draft.mode === "proxy" && !draft.proxy_pool_id && !draft.proxy_url.trim()) {
      toast.error(liveT("taskUI.proxyRequired"));
      return;
    }
    setSaving(true);
    try {
      if (draft.mode === "inherit") {
        await api.deleteProxyRoute(scope, ownerId);
      } else {
        await api.putProxyRoute(scope, ownerId, {
          mode: draft.mode,
          proxy_pool_id: draft.mode === "proxy" ? draft.proxy_pool_id || undefined : undefined,
          proxy_url: draft.mode === "proxy" && !draft.proxy_pool_id ? draft.proxy_url.trim() : undefined,
        });
      }
      await load();
      toast.success(liveT("proxyRoute.updatedToast"));
      onSaved?.();
    } catch (e) {
      toast.error(localizedError(e, liveT));
    } finally {
      setSaving(false);
    }
  };

  const effDisplay = !effectiveProxy || effectiveProxy === "direct" ? t("proxyRoute.direct") : effectiveProxy;
  const globalDisplay = !globalProxy || globalProxy === "direct" ? t("proxyRoute.direct") : globalProxy;

  return (
    <div className="space-y-2 rounded-md border bg-muted/20 p-2.5">
      <div className="flex items-center justify-between gap-2">
        <Label className="flex items-center gap-1.5 text-xs font-medium">
          <RouteIcon className="size-3.5" />
          {t("proxyRoute.sectionTitle")}
        </Label>
        <Link
          href="/system/settings"
          className="inline-flex items-center gap-0.5 text-[11px] text-muted-foreground hover:text-foreground"
        >
          {t("proxyRoute.manage")}
          <ExternalLinkIcon className="size-2.5" />
        </Link>
      </div>

      <div className="flex items-center justify-between gap-2 text-[11px] text-muted-foreground">
        <span>{t("proxyRoute.effective")}</span>
        <span className="max-w-[200px] truncate font-mono text-foreground" title={effDisplay}>
          {loading ? t("proxyRoute.loading") : effDisplay}
        </span>
      </div>

      <ProxyRouteFields
        value={draft}
        onChange={setDraft}
        proxyPool={proxyPool}
        compact
        disabled={loading || saving}
        inheritLabel={t("proxyRoute.inheritGlobalWithValue", { proxy: globalDisplay })}
        idPrefix={`container-proxy-${scope}-${ownerId}`}
      />

      <div className="flex justify-end">
        <Button
          type="button"
          size="sm"
          className="h-7 px-2.5 text-xs"
          disabled={loading || saving || !dirty}
          onClick={() => void handleSave()}
        >
          {saving ? <Loader2Icon className="mr-1 size-3 animate-spin" /> : null}
          {saving ? t("proxyRoute.applying") : t("proxyRoute.apply")}
        </Button>
      </div>
    </div>
  );
}

export function TaskProxyPopoverControl({
  taskId,
  proxyRoute,
  iconOnly = false,
  onUpdated,
}: {
  taskId: string;
  proxyRoute?: TaskProxyRoute;
  iconOnly?: boolean;
  onUpdated?: () => void;
}) {
  const { t, isEn } = useLiveTranslation();
  const [open, setOpen] = React.useState(false);

  const mode = normalizeProxyMode(proxyRoute?.mode);
  const isCustom = mode !== "inherit";
  const badgeText =
    mode === "direct"
      ? t("proxyRoute.direct")
      : mode === "pool"
        ? t("proxyRoute.badgePool")
        : mode === "proxy"
          ? t("proxyRoute.badgeProxy")
          : t("proxyRoute.badgeGlobal");

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        {iconOnly ? (
          <Button
            size="icon"
            variant="ghost"
            className={isCustom ? "text-primary" : "text-muted-foreground"}
            title={`${t("proxyRoute.egressTitle")}: ${formatProxyRouteSummary(proxyRoute, isEn)}`}
            aria-label={t("proxyRoute.configureTaskAria")}
          >
            <RouteIcon className="size-4" />
          </Button>
        ) : (
          <Button
            size="sm"
            variant={isCustom ? "secondary" : "outline"}
            className="h-7 gap-1.5 px-2 text-xs"
            title={formatProxyRouteSummary(proxyRoute, isEn)}
          >
            <RouteIcon className="size-3.5" />
            <span className="hidden sm:inline">{badgeText}</span>
            {isCustom ? <Badge variant="outline" className="h-4 px-1 font-mono text-[10px]">{mode}</Badge> : null}
          </Button>
        )}
      </PopoverTrigger>
      <PopoverContent align="end" className="w-96 space-y-3 text-xs">
        <PopoverHeader>
          <PopoverTitle className="flex items-center gap-1.5 text-sm">
            <RouteIcon className="size-4" />
            {t("proxyRoute.taskPopoverTitle", { id: taskId })}
          </PopoverTitle>
          <PopoverDescription className="text-xs">{t("proxyRoute.taskPopoverDesc")}</PopoverDescription>
        </PopoverHeader>
        <ContainerProxyControlSection
          scope="task"
          ownerId={taskId}
          open={open}
          onSaved={() => {
            onUpdated?.();
          }}
        />
      </PopoverContent>
    </Popover>
  );
}

export function SessionProxyPopoverControl({ conversationId }: { conversationId: number }) {
  const { t, isEn } = useLiveTranslation();
  const [open, setOpen] = React.useState(false);
  const [route, setRoute] = React.useState<TaskProxyRoute | undefined>(undefined);
  const ownerId = `conv-${conversationId}`;

  const refresh = React.useCallback(() => {
    api
      .proxyRoute("session", ownerId)
      .then((res) =>
        setRoute({
          mode: res.mode,
          proxy_pool_id: res.proxy_pool_id,
          proxy_url: res.proxy_url,
          effective_proxy: res.effective_proxy,
        }),
      )
      .catch(() => undefined);
  }, [ownerId]);

  React.useEffect(() => {
    refresh();
  }, [refresh]);

  const mode = normalizeProxyMode(route?.mode);
  const isCustom = mode !== "inherit";
  const badgeText =
    mode === "direct"
      ? t("proxyRoute.direct")
      : mode === "pool"
        ? t("proxyRoute.badgePool")
        : mode === "proxy"
          ? t("proxyRoute.badgeProxy")
          : t("proxyRoute.badgeGlobal");

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          size="sm"
          variant={isCustom ? "secondary" : "outline"}
          className="h-7 gap-1.5 px-2 text-xs"
          title={formatProxyRouteSummary(route, isEn)}
          aria-label={t("proxyRoute.configureSessionAria")}
        >
          <RouteIcon className="size-3.5" />
          <span className="hidden sm:inline">{badgeText}</span>
          {isCustom ? <Badge variant="outline" className="h-4 px-1 font-mono text-[10px]">{mode}</Badge> : null}
        </Button>
      </PopoverTrigger>
      <PopoverContent align="end" className="w-96 space-y-3 text-xs">
        <PopoverHeader>
          <PopoverTitle className="flex items-center gap-1.5 text-sm">
            <RouteIcon className="size-4" />
            {t("proxyRoute.sessionPopoverTitle", { id: conversationId })}
          </PopoverTitle>
          <PopoverDescription className="text-xs">{t("proxyRoute.sessionPopoverDesc")}</PopoverDescription>
        </PopoverHeader>
        <ContainerProxyControlSection
          scope="session"
          ownerId={ownerId}
          open={open}
          onSaved={() => {
            refresh();
          }}
        />
      </PopoverContent>
    </Popover>
  );
}
