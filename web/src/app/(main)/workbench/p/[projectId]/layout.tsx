import { WorkbenchScope } from "@/components/enterprise/workbench-scope";

export function generateStaticParams() {
  return [{ projectId: "_" }];
}

export default function WorkbenchLayout({ children }: { children: React.ReactNode }) {
  return <WorkbenchScope>{children}</WorkbenchScope>;
}
