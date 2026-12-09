const TOKEN_KEY = "artex_token";
const COOKIE_MAX_AGE = 7 * 24 * 60 * 60; // 7 天（秒）

export interface CurrentUser {
  id: string;
  name: string;
  username: string;
  email: string;
  avatar: string;
  role: string;
}

export const auth = {
  hasEnterpriseSession(): boolean {
    return typeof document !== "undefined" && document.cookie.split("; ").includes("artex_enterprise=1");
  },

  getToken(): string | null {
    if (typeof window === "undefined" || auth.hasEnterpriseSession()) return null;
    // Mock demo：无真实登录，返回一个假 token 让路由守卫放行、直接进主界面。
    return localStorage.getItem(TOKEN_KEY) ?? (process.env.NEXT_PUBLIC_MOCK === "1" ? "mock-demo" : null);
  },

  setToken(token: string): void {
    localStorage.setItem(TOKEN_KEY, token);
    // 同步写 cookie，供 Next.js middleware 服务端读取
    const secure = window.location.protocol === "https:" ? "; Secure" : "";
    document.cookie = `${TOKEN_KEY}=${encodeURIComponent(token)}; path=/; max-age=${COOKIE_MAX_AGE}; SameSite=Lax${secure}`;
  },

  clearToken(): void {
    auth.clearStoredToken();
    document.cookie = `${TOKEN_KEY}=; path=/; max-age=0`;
  },

  // logout asks the server to clear the session cookie, then drops the local
  // copy. Community JWTs have no server-side row, so a token copied elsewhere
  // stays valid until it expires. Enterprise OIDC uses leaveEnterprise instead.
  async logout(): Promise<void> {
    const token = auth.getToken();
    try {
      await fetch("/api/auth/logout", {
        method: "POST",
        headers: token ? { Authorization: `Bearer ${token}` } : {},
      });
    } catch {
      // The browser session is still cleared below.
    }
    auth.clearToken();
  },

  clearStoredToken(): void {
    localStorage.removeItem(TOKEN_KEY);
  },

  // 从 JWT payload 的 sub 字段解析当前用户，仅用于展示，不做签名验证。
  getCurrentUser(): CurrentUser | null {
    const token = this.getToken();
    if (!token) return null;
    try {
      const parts = token.split(".");
      if (parts.length !== 3) return null;
      const binary = atob(parts[1].replace(/-/g, "+").replace(/_/g, "/"));
      const bytes = Uint8Array.from(binary, (char) => char.charCodeAt(0));
      const payload = JSON.parse(new TextDecoder().decode(bytes));
      const username: string = payload.sub ?? "ARTEX";
      return {
        id: "1",
        name: username,
        username,
        email: "",
        avatar: "",
        role: "operator",
      };
    } catch {
      return null;
    }
  },
};
