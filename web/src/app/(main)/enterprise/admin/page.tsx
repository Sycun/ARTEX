"use client";

import { useEffect, useState } from "react";

import Link from "next/link";
import { useTranslation } from "react-i18next";

import { Page } from "@/components/enterprise/shell";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { ent, leaveEnterprise, projectPath, type DirectoryAccount, type Me } from "@/lib/enterprise-api";

type Counts = {
  tasks: number;
  findings: number;
  cases: number;
  issued: number;
  cold: number;
  unclaimed: number;
  running: number;
  queued: number;
};

type Sample = {
  findings: number;
  cases: number;
  issued: number;
  cold: number;
  unclaimed: number;
  running: number;
  queued: number;
  message: string;
  loaded?: boolean;
  reused?: boolean;
  current_project?: string;
  baseline?: Counts;
  current?: Counts;
};

export default function AdminPage() {
  const [idp, setIdp] = useState("");
  const [adminMe, setAdminMe] = useState<Me | null>(null);
  const [sample, setSample] = useState<Sample | null>(null);
  const [idpNote, setIdpNote] = useState("");
  const [error, setError] = useState("");
  useEffect(() => {
    void fetch("/api/enterprise/status")
      .then(async (response) => {
        if (!response.ok) throw new Error("无法读取企业身份源");
        const status = await response.json();
        if (status.idp === "oidc") {
          const me = await ent<Me>("/me");
          if (!me.platform || me.gate !== "ready") throw new Error("请使用平台管理员账号登录");
          setAdminMe(me);
        }
        setIdp(status.idp);
        setIdpNote(status.idp_note ?? "");
        if (status.idp === "demo") setSample(await ent<Sample>("/sample"));
      })
      .catch((reason: Error) => setError(reason.message));
  }, []);

  async function load() {
    setError("");
    try {
      setSample(await ent<Sample>("/sample/import", { method: "POST" }));
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "导入没有完成");
    }
  }

  async function refresh() {
    setError("");
    try {
      setSample(await ent<Sample>("/sample"));
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "没有读到样例状态");
    }
  }

  if (idp === "oidc") return <ProductionAdmin me={adminMe} />;
  if (idp !== "demo")
    return (
      <Page title="平台管理">
        <p>{error || idpNote || "正在读取身份源…"}</p>
      </Page>
    );

  const baseline = sample?.baseline;
  const current = sample?.current;

  return (
    <Page title="导入演示样例">
      <div className="max-w-2xl space-y-4 text-sm">
        <p className="text-muted-foreground">
          平台管理用来准备演示：创建项目、任命负责人，并装载
          DEMO-NS-001。成员岗位在项目的成员与职责里授予，由服务端保存。这里不能打开项目里的任务。
        </p>
        {idpNote && <p className="rounded-lg border bg-muted/40 px-3 py-2">{idpNote}</p>}
        <p className="text-muted-foreground">
          DEMO-NS-001 首次装载时热库已签发是 0。历史审核样例 DEMO-RV-001
          是另一份材料，只出现在当前项目计数里，不会改写这份基线，也不会互相覆盖。
        </p>
        <Button onClick={() => void load()}>导入 DEMO-NS-001</Button>
        {error && <p className="text-destructive">{error}</p>}
        {sample && (
          <div className="space-y-3 rounded-xl border p-4">
            <p>{sample.message}</p>
            <div>
              <h2 className="font-medium">首次装载基线</h2>
              <p>项目 A 的脱敏发现：{baseline?.findings ?? sample.findings}</p>
              <p>归并组：{baseline?.cases ?? sample.cases}</p>
              <p>热库中已签发报告：{baseline?.issued ?? sample.issued}</p>
              <p>冷档案：{baseline?.cold ?? sample.cold}，状态可恢复，尚未恢复</p>
              <p>待认领逻辑对象：{baseline?.unclaimed ?? sample.unclaimed}，项目成员不可见</p>
            </div>
            <div>
              <h2 className="font-medium">
                当前项目实际计数{sample.current_project ? ` · ${sample.current_project}` : ""}
              </h2>
              <p>任务：{current?.tasks ?? 0}</p>
              <p>发现：{current?.findings ?? 0}</p>
              <p>归并组：{current?.cases ?? 0}</p>
              <p>已签发报告：{current?.issued ?? 0}</p>
              <p>
                任务启动数 {current?.running ?? sample.running}，排队数 {current?.queued ?? sample.queued}
              </p>
            </div>
            <div className="space-y-2 border-t pt-3">
              <h2 className="font-medium">下一步</h2>
              <p>返回企业首页，可以再看平台管理和项目工作区的区别。</p>
              <p>样例状态就在这张卡片上。再次导入不会清掉报告或审批，也不会多造一份 DEMO-NS-001。</p>
              <p>要进入项目看任务，请退出后使用梁阅登录。这是正常登录，不会把项目权限留在平台管理员身上。</p>
              <div className="flex flex-wrap gap-2">
                <Button asChild variant="outline">
                  <Link href="/enterprise">返回企业首页</Link>
                </Button>
                <Button variant="outline" onClick={() => void refresh()}>
                  查看样例状态
                </Button>
                <Button onClick={() => void leaveEnterprise("/login?switch=reader")}>退出并使用项目审核账号登录</Button>
              </div>
            </div>
          </div>
        )}
      </div>
    </Page>
  );
}

function ProductionAdmin({ me }: { me: Me | null }) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState("");
  const [createdSelfProjectId, setCreatedSelfProjectId] = useState("");
  const [accounts, setAccounts] = useState<DirectoryAccount[]>([]);
  const [names, setNames] = useState<Record<string, string>>({});
  const [dirBusy, setDirBusy] = useState("");
  const [dirMessage, setDirMessage] = useState("");

  async function loadDirectory() {
    try {
      const res = await ent<{ items: DirectoryAccount[] }>("/admin/directory");
      setAccounts(res.items ?? []);
      setNames((prev) => {
        const next = { ...prev };
        for (const item of res.items ?? []) {
          if (next[item.subject] === undefined) {
            next[item.subject] = item.gate === "pending_bind" ? "" : item.name;
          }
        }
        return next;
      });
    } catch (reason) {
      setDirMessage(reason instanceof Error ? reason.message : t("enterprise.directoryUpdateFailed"));
    }
  }

  useEffect(() => {
    void loadDirectory();
  }, []);

  async function submitProject(event: React.FormEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const formData = new FormData(form);
    const body = Object.fromEntries(formData);
    const ownerSubject = String(formData.get("owner_subject") ?? "").trim();
    setBusy(true);
    setResult("");
    setCreatedSelfProjectId("");
    try {
      const project = await ent<{ id: string; code: string; name: string }>("/projects", {
        method: "POST",
        body: JSON.stringify(body),
      });
      const isSelf = Boolean(me?.oidc_subject && ownerSubject === me.oidc_subject);
      if (isSelf) {
        setResult(t("enterprise.projectCreatedSelf", { code: project.code, name: project.name }));
        setCreatedSelfProjectId(project.id);
      } else {
        setResult(t("enterprise.projectCreated", { code: project.code, name: project.name }));
      }
      form.reset();
      await loadDirectory();
    } catch (reason) {
      setResult(reason instanceof Error ? reason.message : t("enterprise.projectCreateFailed"));
    } finally {
      setBusy(false);
    }
  }

  async function updateAccount(item: DirectoryAccount, status: "active" | "disabled") {
    const targetName = (names[item.subject] ?? "").trim() || (item.gate !== "pending_bind" ? item.name : "");
    setDirBusy(item.subject);
    setDirMessage("");
    try {
      await ent<DirectoryAccount>("/admin/directory", {
        method: "POST",
        body: JSON.stringify({ subject: item.subject, name: targetName, status }),
      });
      await loadDirectory();
    } catch (reason) {
      setDirMessage(reason instanceof Error ? reason.message : t("enterprise.directoryUpdateFailed"));
    } finally {
      setDirBusy("");
    }
  }

  function statusLabel(gate: DirectoryAccount["gate"]) {
    if (gate === "ready") return t("enterprise.directoryStatusActive");
    if (gate === "disabled") return t("enterprise.directoryStatusDisabled");
    return t("enterprise.directoryStatusPending");
  }

  return (
    <Page title={t("enterprise.platformAdmin")}>
      <div className="max-w-3xl space-y-8">
        <section className="space-y-4 rounded-xl border p-4">
          <h2 className="font-medium text-base">{t("enterprise.newProject")}</h2>
          <form onSubmit={submitProject} className="max-w-lg space-y-4">
            <p className="text-muted-foreground text-sm">{t("enterprise.ownerHint")}</p>
            {[
              ["code", t("enterprise.projectCode")],
              ["name", t("enterprise.projectName")],
              ["owner_name", t("enterprise.ownerName")],
              ["owner_subject", t("enterprise.ownerSubject")],
            ].map(([key, label]) => (
              <div key={key} className="space-y-1.5">
                <Label htmlFor={key}>{label}</Label>
                <Input id={key} name={key} required />
              </div>
            ))}
            <div className="flex flex-wrap items-center gap-2">
              <Button type="submit" disabled={busy}>
                {t(busy ? "enterprise.creatingProject" : "enterprise.newProject")}
              </Button>
              {createdSelfProjectId && (
                <Button asChild variant="outline">
                  <Link href={projectPath(createdSelfProjectId)}>{t("enterprise.enterCreatedProject")}</Link>
                </Button>
              )}
            </div>
            {result && <p role="status" className="text-sm">{result}</p>}
          </form>
        </section>

        <section className="space-y-4 rounded-xl border p-4">
          <div className="flex items-center justify-between gap-2">
            <h2 className="font-medium text-base">{t("enterprise.directoryTitle")}</h2>
            <Button variant="outline" size="sm" onClick={() => void loadDirectory()}>
              {t("enterprise.directoryRefresh")}
            </Button>
          </div>
          <p className="text-muted-foreground text-sm">{t("enterprise.directoryHint")}</p>
          {dirMessage && <p className="text-destructive text-sm">{dirMessage}</p>}
          {accounts.length === 0 ? (
            <p className="text-muted-foreground text-sm">{t("enterprise.directoryEmpty")}</p>
          ) : (
            <div className="space-y-3">
              {accounts.map((item) => (
                <div key={item.id} className="flex flex-wrap items-end justify-between gap-3 rounded-lg border p-3 text-sm">
                  <div className="min-w-56 flex-1 space-y-1">
                    <p className="font-medium">
                      {statusLabel(item.gate)} · <code className="font-mono text-xs">{item.subject}</code>
                    </p>
                    <Input
                      aria-label={t("enterprise.directoryEmployeeName")}
                      placeholder={t("enterprise.directoryEmployeeName")}
                      value={names[item.subject] ?? ""}
                      onChange={(e) => setNames((prev) => ({ ...prev, [item.subject]: e.target.value }))}
                      className="max-w-xs"
                    />
                  </div>
                  <div className="flex gap-2">
                    {item.gate !== "ready" && (
                      <Button
                        size="sm"
                        disabled={dirBusy === item.subject || !(names[item.subject] ?? "").trim()}
                        onClick={() => void updateAccount(item, "active")}
                      >
                        {t(item.gate === "disabled" ? "enterprise.directoryRestore" : "enterprise.directoryVerify")}
                      </Button>
                    )}
                    {item.gate === "ready" && (
                      <Button
                        size="sm"
                        variant="outline"
                        disabled={dirBusy === item.subject}
                        onClick={() => void updateAccount(item, "disabled")}
                      >
                        {t("enterprise.directoryDisable")}
                      </Button>
                    )}
                  </div>
                </div>
              ))}
            </div>
          )}
        </section>
      </div>
    </Page>
  );
}
