"use client";

import * as React from "react";

import { DownloadIcon, Loader2Icon } from "lucide-react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { api } from "@/lib/api";
import { buildFindingReportMarkdown, collectFindingReport, findingReportFilename } from "@/lib/finding-report-export";

export function FindingReportExportButton({ findingId, contextTask }: { findingId: string; contextTask?: string }) {
  const { t } = useTranslation();
  const [exporting, setExporting] = React.useState(false);
  const busy = React.useRef(false);

  async function exportReport() {
    if (busy.current) return;
    busy.current = true;
    setExporting(true);
    const pageUrl = window.location.href;
    try {
      const data = await collectFindingReport(api, findingId, contextTask);
      const markdown = buildFindingReportMarkdown(data, pageUrl);
      const url = URL.createObjectURL(new Blob([markdown], { type: "text/markdown;charset=utf-8" }));
      const anchor = document.createElement("a");
      anchor.href = url;
      anchor.download = findingReportFilename(data.finding);
      document.body.append(anchor);
      anchor.click();
      anchor.remove();
      window.setTimeout(() => URL.revokeObjectURL(url), 1000);
      const omitted = data.packets.some((packet) =>
        [packet.request, packet.response].some((body) => body.binary || body.truncated),
      );
      if (omitted) {
        toast.warning(t("findingExport.omittedToast"));
      } else {
        toast.success(t("findingExport.successToast"));
      }
    } catch (error) {
      toast.error(
        t("findingExport.failedToast", {
          error: error instanceof Error ? error.message : t("findingExport.retryLater"),
        }),
      );
    } finally {
      busy.current = false;
      setExporting(false);
    }
  }

  return (
    <Button
      variant="outline"
      size="sm"
      onClick={() => void exportReport()}
      disabled={exporting}
      aria-busy={exporting}
      title={t("findingExport.title")}
    >
      {exporting ? (
        <Loader2Icon data-icon="inline-start" className="animate-spin" />
      ) : (
        <DownloadIcon data-icon="inline-start" />
      )}
      {exporting ? t("findingExport.exporting") : t("findingExport.button")}
    </Button>
  );
}
