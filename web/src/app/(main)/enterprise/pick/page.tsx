"use client";

import { Suspense, useEffect, useState } from "react";

import { useSearchParams } from "next/navigation";

import { Button } from "@/components/ui/button";
import { ent } from "@/lib/enterprise-api";
import { legacyOperatorDestination, workbenchPath } from "@/lib/workbench-path";

type Project = { id: string; code: string; name: string; post: string };
type Entry = { projects: Project[]; name: string };

export default function PickProjectPage() {
  return (
    <Suspense fallback={<p className="p-8 text-sm text-muted-foreground">正在读取项目…</p>}>
      <PickProject />
    </Suspense>
  );
}

function PickProject() {
  const search = useSearchParams();
  const next = search.get("next");
  const [entry, setEntry] = useState<Entry | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    ent<Entry>("/entry")
      .then(setEntry)
      .catch((reason: Error) => setError(reason.message));
  }, []);

  function choose(id: string) {
    const dest = next ? legacyOperatorDestination(next, id) : workbenchPath(id, "tasks");
    window.location.assign(dest.startsWith("/workbench/p/") ? dest : workbenchPath(id, "tasks"));
  }

  return (
    <div className="mx-auto flex max-w-lg flex-1 flex-col gap-4 p-8">
      <h1 className="text-xl font-semibold">选择项目</h1>
      <p className="text-sm text-muted-foreground">
        {entry?.name ? `${entry.name}，` : ""}选择后进入这个项目的工作台。项目写在地址里。
      </p>
      {error && <p className="text-sm text-destructive">{error}</p>}
      <div className="space-y-2">
        {entry?.projects.map((project) => (
          <Button
            key={project.id}
            variant="outline"
            className="w-full justify-start"
            onClick={() => choose(project.id)}
          >
            {project.name} · {project.code}
          </Button>
        ))}
      </div>
    </div>
  );
}
