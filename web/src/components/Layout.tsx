import { hasTenantScope as principalHasTenantScope, runsUserId, surfacesOf } from "../lib/visibility";
import { useEffect, useState } from "react";
import { Link, Outlet, useOutletContext } from "react-router-dom";
import { Moon, PanelLeftClose, PanelLeftOpen, Sun } from "lucide-react";
import { Principal, UserSummary, getHealth, getWhoami, listUsers } from "../api";
import { setPageTenant } from "../lib/uiTenant";
import { useTheme } from "../hooks/useTheme";
import PauseControls from "./PauseControls";
import NoTraceOverrideBanner from "./NoTraceOverrideBanner";
import OpenModeBanner from "./OpenModeBanner";
import SignInAttackBanner from "./SignInAttackBanner";
import OAuthReauthBanner from "./OAuthReauthBanner";
import { type UserOption, appliedUserId, filterUsers, userOptions } from "../lib/userOptions";
import { visibleNavTree } from "./navItems";
import SidebarNav from "./SidebarNav";
import Combobox, { type ComboRow } from "./Combobox";
import AccountMenu from "./AccountMenu";
import TenantCombobox from "./TenantCombobox";
import GuestTenantMenu, { TenantRefusedBanner } from "./GuestTenantMenu";
import LanguageMenu from "./LanguageMenu";
import { PageErrorBoundary } from "./ErrorBoundary";
import { useWebT, type WebT } from "../i18n";

const USER_ID_KEY = "loomcycle.userId";
const SIDEBAR_KEY = "loomcycle.sidebar.collapsed";

function userRow(t: WebT, u: UserOption): ComboRow {
  if (u.id === "") return { id: "", label: t("shell.user.none"), quiet: true };
  return { id: u.id, label: u.id, hint: u.hint };
}

// Refresh the user picker every 30 s. Activity stats (running counts)
// drift fast on busy deployments; the dropdown is rendered with the
// most recent counts each time it opens.
const REFRESH_MS = 30_000;

// The top bar's version slot: still loading (null), the server's version, or
// why there is none — the last two are shown translated.
type VersionSlot = null | { version: string } | "unknown" | "offline";

export default function Layout() {
  // user_id is the gating context for the run-list query. Persisted in
  // localStorage so the operator doesn't have to re-pick on every
  // navigation. Authentication is the HttpOnly session cookie the server
  // sets at sign-in; the browser holds no token, and we don't manage it here.
  const [userId, setUserId] = useState<string>(() => localStorage.getItem(USER_ID_KEY) ?? "");
  const [users, setUsers] = useState<UserSummary[]>([]);
  const [usersErr, setUsersErr] = useState<string | null>(null);
  // What the user field shows: the applied userId, or text being typed that has
  // not been applied yet.
  const [draftUser, setDraftUser] = useState(userId);
  const [version, setVersion] = useState<VersionSlot>(null);
  const { theme, toggle: toggleTheme } = useTheme();
  const t = useWebT();

  // The authenticated principal (RFC L / multi-tenant UI authz), resolved
  // from GET /v1/_me on boot. Drives the role: super-admin (is_admin) sees
  // all tenants + every tab; a tenant sees only its own workspace. A 401
  // redirects to /login inside the api layer, so a failure here is a
  // non-auth error. `undefined` = still loading.
  const [principal, setPrincipal] = useState<Principal | null | undefined>(undefined);
  const [principalErr, setPrincipalErr] = useState<string | null>(null);
  const isAdmin = principal?.is_admin === true;
  // RFC AS §4: a substrate:tenant operator additionally sees the tenant-scoped
  // surfaces. Admin, legacy, and open-mode principals all report is_admin:true
  // (handleWhoami), so they already see every item via canSee's admin branch
  // — no open-mode special case needed here.
  const signedIn = !!principal?.auth?.gate && !principal.open_mode;
  // Set while the person works here as a guest of another tenant.
  const homeTenant = principal?.auth?.home_tenant;
  const hasTenantScope = principalHasTenantScope(principal?.scopes);
  // RFC EZ §4: what the server says this principal may reach, page by page. Where
  // it answers, the nav and the settings menu follow it; the role is the fallback.
  const surfaces = surfacesOf(principal);

  // Super-admin tenant-focus (?tenant=): "" = all tenants (admin's default
  // global view). A tenant principal can't set this — the backend forces
  // its own tenant regardless — so it stays "" for non-admins and the
  // switcher is admin-only. Threaded into the user picker + the runs view.
  const [focusTenant, setFocusTenant] = useState<string>("");
  const [draftTenant, setDraftTenant] = useState<string>("");

  // Left-sidebar collapse: icons-only (collapsed) vs icons+labels. Persisted
  // so the operator's choice survives navigation and reload.
  const [navCollapsed, setNavCollapsed] = useState<boolean>(
    () => localStorage.getItem(SIDEBAR_KEY) === "1",
  );

  useEffect(() => {
    localStorage.setItem(USER_ID_KEY, userId);
    // userId also changes from outside the field (a tenant-focus switch resets
    // it; a tenant's own subject is defaulted on boot) — keep the field in step.
    setDraftUser(userId);
  }, [userId]);

  useEffect(() => {
    localStorage.setItem(SIDEBAR_KEY, navCollapsed ? "1" : "0");
  }, [navCollapsed]);

  // Resolve identity first — everything below branches on the role.
  useEffect(() => {
    let cancelled = false;
    getWhoami()
      .then((p) => {
        if (cancelled) return;
        // RFC FA §3.7a: a user awaiting approval reaches nothing else.
        if (p.auth?.status === "pending") {
          window.location.replace("/ui/pending");
          return;
        }
        setPageTenant(p.tenant_id);
        setPrincipal(p);
        // A tenant's workspace defaults to its own subject's runs so the
        // runs view is populated immediately without picking a user.
        if (!p.is_admin && !p.open_mode) {
          setUserId((cur) => cur || p.subject);
        }
      })
      .catch((e) => {
        if (!cancelled) {
          setPrincipal(null);
          setPrincipalErr(e instanceof Error ? e.message : String(e));
        }
      });
    return () => {
      cancelled = true;
    };
  }, []);

  // Fetch the running binary's version once on mount.
  useEffect(() => {
    let cancelled = false;
    getHealth()
      .then((h) => !cancelled && setVersion(h.version ? { version: h.version } : "unknown"))
      .catch(() => !cancelled && setVersion("offline"));
    return () => {
      cancelled = true;
    };
  }, []);

  // Poll /v1/_users for the picker. Since v0.16.x /v1/_users is tenant-
  // scoped (any authenticated principal): a tenant sees only its own
  // tenant's users; an admin sees all, or one tenant via ?tenant= when
  // focused. Wait for the principal to resolve before the first fetch.
  useEffect(() => {
    if (!principal) {
      setUsers([]);
      setUsersErr(null);
      return;
    }
    let cancelled = false;
    const fetchOnce = async () => {
      try {
        // focusTenant only takes effect for admins (ignored server-side
        // for tenants); "" → the caller's own scope (all for admin).
        const resp = await listUsers(focusTenant || undefined);
        if (!cancelled) {
          setUsers(resp.users ?? []);
          setUsersErr(null);
        }
      } catch (e) {
        if (!cancelled) setUsersErr(e instanceof Error ? e.message : String(e));
      }
    };
    fetchOnce();
    const t = setInterval(fetchOnce, REFRESH_MS);
    return () => {
      cancelled = true;
      clearInterval(t);
    };
  }, [principal, focusTenant]);

  // Identity gate: hold the shell until we know the role (a 401 has
  // already redirected to /login by here). A non-auth failure shows a
  // clear error rather than a half-rendered, mis-scoped UI.
  if (principal === undefined && principalErr === null) {
    return <div className="auth-splash">{t("shell.authenticating")}</div>;
  }
  if (principalErr !== null) {
    return (
      <div className="auth-splash auth-error">
        <TenantRefusedBanner />
        {t("shell.identityError", { error: principalErr })}
        <div>
          <a href="/ui/login">{t("shell.signInAgain")}</a>
        </div>
      </div>
    );
  }

  const knownUsers = userOptions(users, (u) =>
    u.running_count > 0
      ? t("shell.count.running", { count: u.running_count })
      : t("shell.count.runs", { count: u.total_count }),
  );
  const versionText =
    version === null
      ? "…"
      : version === "unknown"
        ? t("shell.version.unknown")
        : version === "offline"
          ? t("shell.version.offline")
          : version.version;

  return (
    <div className="layout">
      <aside className={"sidebar" + (navCollapsed ? " sidebar-collapsed" : "")}>
        {/* Per-page visibility (RFC EZ §4): the server's capability summary
            (/v1/_me effective.surfaces) decides each item — what the route gates
            and access-control lists would say to the page's primary request —
            and the role class (RFC AS §4) is the fallback for a page it does not
            answer. The server still enforces every route (defence in depth). */}
        <SidebarNav tree={visibleNavTree(isAdmin, hasTenantScope, surfaces)} collapsed={navCollapsed} />
        <button
          type="button"
          className="sidebar-toggle"
          title={navCollapsed ? t("shell.expandMenu") : t("shell.collapseMenu")}
          onClick={() => setNavCollapsed((c) => !c)}
        >
          {navCollapsed ? <PanelLeftOpen size={18} /> : <PanelLeftClose size={18} />}
          {!navCollapsed && <span className="sidebar-label">{t("shell.collapse")}</span>}
        </button>
      </aside>
      <div className="main-col">
        <header className="topbar">
          <div className="brand">
            <Link to="/" aria-label={t("shell.home")}>
              {/* Wordmark from web/public (served under the Vite base "/ui/").
                  Two variants — the wordmark is recoloured per theme so it reads
                  on the topbar; the loom-mark keeps its brand colours in both.
                  light → black-ink wordmark, dark → near-white wordmark. */}
              <img
                src={theme === "light" ? "/ui/loomcycle-logo-light.svg" : "/ui/loomcycle-logo.svg"}
                /* i18n-allow: product name */ alt="loomcycle"
                className="brand-logo"
              />
            </Link>
            <span className="version">{versionText}</span>
          </div>
          <button
            type="button"
            className="theme-toggle"
            onClick={toggleTheme}
            title={theme === "dark" ? t("shell.theme.toLight") : t("shell.theme.toDark")}
            aria-label={t("shell.theme.toggle")}
          >
            {theme === "dark" ? <Sun size={16} /> : <Moon size={16} />}
          </button>
          <LanguageMenu />
          {isAdmin && <PauseControls />}
          {/* Role/tenant badge — super-admin sees all tenants; a tenant is
              scoped to its own. */}
          {principal && (
            <span
              className={"role-badge " + (isAdmin ? "role-admin" : "role-tenant")}
              title={t("shell.role.subject", { subject: principal.subject })}
            >
              {isAdmin
                ? t("shell.role.superAdmin")
                : homeTenant
                  ? t("shell.role.guest", { tenant: principal.tenant_id })
                  : t("shell.role.tenant", { tenant: principal.tenant_id })}
            </span>
          )}
          {/* The tenants the person may work in (RFC IP): their own, and each
              that admitted them as a guest. */}
          {signedIn && principal && <GuestTenantMenu current={principal.tenant_id} />}
          {/* Super-admin tenant-focus switcher: narrows the workspace to one
              tenant (or all when blank). Changing focus resets the picked
              user since user_ids don't carry across tenants. Admin-only —
              tenants are locked to their own tenant by the backend. */}
          {isAdmin && (
            <form
              className="tenant-switcher"
              onSubmit={(e) => {
                e.preventDefault();
                setFocusTenant(draftTenant.trim());
                setUserId("");
              }}
            >
              <label htmlFor="tenant_focus">{t("shell.tenant.label")}</label>
              <TenantCombobox
                id="tenant_focus"
                value={draftTenant}
                onChange={setDraftTenant}
                onPick={(t) => {
                  // Picking a row is a complete answer — apply it without a
                  // second Enter. "" (the "all tenants" row) clears the focus.
                  setDraftTenant(t);
                  setFocusTenant(t);
                  setUserId("");
                }}
                enabled={isAdmin}
                placeholder={t("shell.tenant.all")}
                title={t("shell.tenant.title")}
              />
              {focusTenant && (
                <button
                  type="button"
                  className="manual-btn"
                  title={t("shell.tenant.clear")}
                  onClick={() => {
                    setFocusTenant("");
                    setDraftTenant("");
                    setUserId("");
                  }}
                >
                  ✕
                </button>
              )}
            </form>
          )}
          {/* User field: a combobox over the users this tenant scope has seen
              (GET /v1/_users, already narrowed by the tenant focus). Picking a
              row applies it; so does typing ANY id and pressing Enter — the list
              is derived from runs, so a subject with no runs yet (or one whose
              documents the operator needs to reach) can only be typed. The
              "no user" row, or Enter on a blank field, clears it. */}
          <form
            className="user-picker"
            onSubmit={(e) => {
              e.preventDefault();
              setUserId(appliedUserId(draftUser));
            }}
          >
            {usersErr && (
              <span className="picker-err" title={usersErr}>
                {t("shell.user.unavailable")}
              </span>
            )}
            <label htmlFor="user_select">{t("shell.user.label")}</label>
            <Combobox
              id="user_select"
              value={draftUser}
              onChange={setDraftUser}
              onPick={setUserId}
              rows={(q) => filterUsers(knownUsers, q).map((u) => userRow(t, u))}
              // Unapplied text is discarded on leaving the field, so what it
              // shows at rest is always the user the views are actually scoped
              // to — never a half-typed id that was not applied.
              onBlur={() => setDraftUser(userId)}
              placeholder={t("shell.user.placeholder")}
              title={t("shell.user.title")}
              listLabel={t("shell.user.known")}
              toggleLabel={t("shell.user.showKnown")}
            />
          </form>
          {/* The account menu, rightmost, is rendered for EVERY role: it holds
              Log out, the only way out of a session. */}
          <AccountMenu
            isAdmin={isAdmin}
            hasTenantScope={hasTenantScope}
            surfaces={surfaces}
            // Their account is their home tenant's: its routes refuse a guest.
            signedIn={signedIn && !homeTenant}
          />
        </header>
        <TenantRefusedBanner />
        <OpenModeBanner principal={principal} />
        {isAdmin && <SignInAttackBanner />}
        {(isAdmin || hasTenantScope) && <NoTraceOverrideBanner />}
        {principal && <OAuthReauthBanner canManageTenant={isAdmin || hasTenantScope} />}
        <main className="content">
          <PageErrorBoundary>
            <Outlet
              context={{ userId, runsUserId: runsUserId(principal, userId), principal: principal ?? null, focusTenant }}
            />
          </PageErrorBoundary>
        </main>
      </div>
    </div>
  );
}

interface LayoutContext {
  userId: string;
  runsUserId: string;
  principal: Principal | null;
  focusTenant: string;
}

// Child routes read userId via this helper. It is the user the picker names:
// the browse pages (documents, paths, ontology, review) open that subject,
// which a member's browse grant may allow.
export function useUserId(): string {
  return useOutletContext<LayoutContext>().userId;
}

// useRunsUserId is whose runs the run views (runs list, run terminal, inbox)
// show: the picked user, except for a member, which reads only its own runs —
// another user's list would only ever come back empty.
export function useRunsUserId(): string {
  return useOutletContext<LayoutContext>().runsUserId;
}

// usePrincipal exposes the resolved identity to child views (role-aware
// rendering). Null only in the brief pre-resolution window or a non-auth
// error (the Layout gates rendering on it, so views generally see it set).
export function usePrincipal(): Principal | null {
  return useOutletContext<LayoutContext>().principal;
}

// useTraceURLTemplate is the operator's run-to-trace link template, or "".
// Tolerates rendering outside the Layout (a pane under test), where there is
// no outlet context and so no link.
export function useTraceURLTemplate(): string {
  return useOutletContext<LayoutContext | undefined>()?.principal?.trace_url_template ?? "";
}

// useFocusTenant is the super-admin tenant-focus (?tenant=); "" = all
// tenants / the caller's own scope. Views thread it into tenant-scoped
// reads (e.g. listAgents) so the admin's switcher narrows the workspace.
export function useFocusTenant(): string {
  return useOutletContext<LayoutContext>().focusTenant;
}
