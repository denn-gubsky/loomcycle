import { Navigate, useParams } from "react-router-dom";
import { canSee, grantOf, hasTenantScope as principalHasTenantScope, surfacesOf } from "../lib/visibility";
import { NAV_ITEMS } from "../components/navItems";
import { usePrincipal } from "../components/Layout";
import { CredentialsPanel } from "../components/CredentialsPanel";
import LanesView from "./LanesView";
import OntologySection from "./OntologyPage";
import TaxonomyStudio from "./TaxonomyStudio";
import LimitsView from "./LimitsView";
import RoutingView from "./RoutingView";
import TelemetryView from "./TelemetryView";
import RetentionView from "./RetentionView";
import ErasureView from "./ErasureView";
import PresetsView from "./PresetsView";
import MaintenanceView from "./MaintenanceView";
import RuntimeView from "./RuntimeView";
import SignInAttacksView from "./SignInAttacksView";
import HealthView from "./HealthView";
import { useSystemT } from "../i18n/system";
import { navItemKey } from "../i18n/en/nav";

// The tenant's and the runtime's configuration pages — what the Settings hub
// (the top bar's gear) used to hold as tabs. Each is now a page of its own in the
// left nav's groups (credentials in connections, ontology in knowledge, limits
// and routing in cost & models, retention and erasure in compliance, the
// operator plane in system), at /<section>; /settings/<section> redirects there.
// They web-reach the critical `loomcycle` CLI + tenant surfaces so a no-shell
// deployment (TrueNAS — RFC AR) stays operable.
//
// Data is tenant-scoped server-side (a tenant operator sees only its own
// tenant), and the backend gates every surface too (defence in depth).
export const SECTION_IDS = [
  "credentials",
  "limits",
  "routing",
  "ontology",
  "taxonomy-studio",
  "telemetry",
  "retention",
  "erasure",
  "presets",
  "runtime",
  "lanes",
  "maintenance",
  "health",
  "sign-in-attacks",
] as const;

export type SectionId = (typeof SECTION_IDS)[number];

const FILL_SECTIONS: ReadonlySet<SectionId> = new Set<SectionId>(["ontology", "taxonomy-studio", "limits", "routing", "credentials", "erasure", "telemetry", "retention", "runtime", "lanes", "presets", "maintenance", "health", "sign-in-attacks"]);

// SettingsRedirect keeps the hub's old addresses working: /settings/<section> is
// now /<section>. A bare /settings, or a section that no longer exists there,
// goes to the start page.
export function SettingsRedirect() {
  const { section } = useParams<{ section?: string }>();
  return <Navigate to={settingsRedirectTarget(section)} replace />;
}

export function settingsRedirectTarget(section: string | undefined): string {
  return section && (SECTION_IDS as readonly string[]).includes(section) ? "/" + section : "/";
}

// SectionPage renders one section, for a viewer the nav would show it to. The nav
// hides it from anyone else, so this is reached only by a pasted link — and a
// blank page reads as broken rather than as forbidden, so it says which it is.
export default function SectionPage({ id }: { id: SectionId }) {
  const principal = usePrincipal();
  const t = useSystemT();
  // A null principal = open mode / pre-resolution → admin-equivalent (matches
  // handleWhoami's open-mode synthetic admin). Layout only renders this view
  // once the principal has resolved, so this reflects the real role.
  const isAdmin = !principal || principal.is_admin;
  const item = NAV_ITEMS.find((it) => it.id === id);
  const allowed =
    !!item &&
    canSee(item.vis, isAdmin, principalHasTenantScope(principal?.scopes), grantOf(surfacesOf(principal), id));

  if (!allowed) {
    return (
      <div className="settings-view">
        <div className="settings-panel">
          <h2>{item ? t.dynamic(navItemKey(item), item.label) : id}</h2>
          <p className="settings-help">{t("system.section.forbidden")}</p>
        </div>
      </div>
    );
  }

  return (
    // The ontology, limits, routing and credentials are two-pane consoles that fill the content area;
    // the other sections are single-column panels at reading width.
    <div className={FILL_SECTIONS.has(id) ? "settings-view settings-view-fill" : "settings-view"}>
      <div className="settings-body">
        {id === "credentials" && <CredentialsPanel />}
        {id === "limits" && <LimitsView />}
        {id === "routing" && <RoutingView />}
        {id === "ontology" && <OntologySection />}
        {id === "taxonomy-studio" && <TaxonomyStudio />}
        {id === "telemetry" && <TelemetryView />}
        {id === "retention" && <RetentionView />}
        {id === "erasure" && <ErasureView />}
        {id === "presets" && <PresetsView />}
        {id === "runtime" && <RuntimeView />}
        {id === "lanes" && <LanesView />}
        {id === "maintenance" && <MaintenanceView />}
        {id === "health" && <HealthView />}
        {id === "sign-in-attacks" && <SignInAttacksView />}
      </div>
    </div>
  );
}

// ─── Credentials (RFC AR) — the panel lives in ../components/CredentialsPanel
// (shared with the standalone My Credentials page, RFC CN). ──────────────────
