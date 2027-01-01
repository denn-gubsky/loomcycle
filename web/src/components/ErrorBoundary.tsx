import { Component, type ErrorInfo, type ReactNode } from "react";
import { useLocation } from "react-router-dom";
import { useWebT } from "../i18n";

interface BoundaryProps {
  fallback: ReactNode;
  /** A new value after a failure tries the children again. */
  resetKey?: string;
  children: ReactNode;
}

// React offers error boundaries to class components only. The error goes to the
// console and never to the page: its message can quote what a request carried.
class Boundary extends Component<BoundaryProps, { failed: boolean }> {
  state = { failed: false };

  static getDerivedStateFromError() {
    return { failed: true };
  }

  componentDidCatch(error: unknown, info: ErrorInfo) {
    console.error("loomcycle: the page could not be rendered", error, info.componentStack);
  }

  componentDidUpdate(prev: BoundaryProps, prevState: { failed: boolean }) {
    // prevState: a page that fails as it opens changes the key and fails in one
    // update, and must not be tried again for that.
    if (this.state.failed && prevState.failed && prev.resetKey !== this.props.resetKey) {
      this.setState({ failed: false });
    }
  }

  render() {
    return this.state.failed ? this.props.fallback : this.props.children;
  }
}

function CrashNotice({ scope }: { scope: "app" | "page" }) {
  const t = useWebT();
  return (
    <div className="auth-splash auth-error" role="alert">
      <strong>{scope === "app" ? t("error.crash.app") : t("error.crash.page")}</strong>
      <div>{scope === "app" ? t("error.crash.appHint") : t("error.crash.pageHint")}</div>
      <button type="button" className="console-btn" onClick={() => window.location.reload()}>
        {t("error.crash.reload")}
      </button>
    </div>
  );
}

/** The last resort: the shell itself, or a page outside it, failed to render. */
export function AppErrorBoundary({ children }: { children: ReactNode }) {
  return <Boundary fallback={<CrashNotice scope="app" />}>{children}</Boundary>;
}

/** Around the routed page, inside the shell: the menu and the top bar stay, and
 * any navigation (also to the same page) tries again. The key is not a React
 * `key`, so pages that stay mounted across their own routes still do. */
export function PageErrorBoundary({ children }: { children: ReactNode }) {
  const location = useLocation();
  return (
    <Boundary fallback={<CrashNotice scope="page" />} resetKey={location.key}>
      {children}
    </Boundary>
  );
}
