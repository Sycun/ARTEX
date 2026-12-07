// 请求项目每次调用时从地址栏解析，不做模块级绑定：
// 渲染期副作用绑定在 concurrent/StrictMode 下会泄漏，且父子 effect 顺序不可靠。
export function requestProjectFromLocation() {
  if (typeof window === "undefined") return "";
  return workbenchProjectFromPath(window.location.pathname);
}

export function workbenchProjectFromPath(pathname: string) {
  if (!pathname) return "";
  const clean = decodePath(pathname).replace(/\/+$/, "");
  const match = clean.match(/^\/workbench\/p\/([^/]+)/);
  if (!match) return "";
  const id = decodeURIComponent(match[1]);
  return id && id !== "_" ? id : "";
}

export function workbenchPath(projectId: string, suffix = "tasks") {
  const rest = suffix.replace(/^\//, "");
  const base = `/workbench/p/${encodeURIComponent(projectId)}`;
  return rest ? `${base}/${rest}` : base;
}

export function isLegacyOperatorPath(pathname: string) {
  const path = decodePath(pathname).replace(/\/+$/, "") || "/";
  return (
    path === "/dashboard" ||
    path.startsWith("/dashboard/") ||
    path === "/chat" ||
    path.startsWith("/chat/") ||
    path === "/function" ||
    path.startsWith("/function/")
  );
}

export function functionHref(href: string) {
  if (typeof window === "undefined") return href;
  const project = workbenchProjectFromPath(window.location.pathname);
  if (!project) return href;
  return rewriteOperatorHref(href, project);
}

export function rewriteOperatorHref(href: string, projectId: string) {
  let url: URL;
  try {
    url = new URL(href, "http://artex.local");
  } catch {
    return href;
  }
  if (url.origin !== "http://artex.local") return href;
  const path = url.pathname.replace(/\/+$/, "") || "/";
  let rest = "";
  if (path === "/function" || path.startsWith("/function/")) rest = path.slice("/function/".length);
  else if (path === "/dashboard" || path.startsWith("/dashboard/")) rest = path.slice(1);
  else if (path === "/chat" || path.startsWith("/chat/")) rest = path.slice(1);
  else return href;
  return workbenchPath(projectId, rest) + url.search + url.hash;
}

export function legacyOperatorDestination(href: string, projectId: string) {
  return rewriteOperatorHref(href, projectId);
}

function decodePath(pathname: string) {
  try {
    return decodeURIComponent(pathname);
  } catch {
    return pathname;
  }
}
