import { useEffect, useState } from "react";
import { Navigate, useParams } from "react-router-dom";
import { canSee, grantOf, hasTenantScope as principalHasTenantScope, surfacesOf } from "../lib/visibility";
import { NAV_ITEMS } from "../components/navItems";
import {
  PresetUnit,
  getEnvTemplate,
  listPresets,
  showPreset,
} from "../api";
import { usePrincipal } from "../components/Layout";
import { CredentialsPanel } from "../components/CredentialsPanel";
import LanesView from "./LanesView";
import OntologySection from "./OntologyPage";
import LimitsView from "./LimitsView";
import RoutingView from "./RoutingView";
import TelemetryView from "./TelemetryView";
import RetentionView from "./RetentionView";
import ErasureView from "./ErasureView";
import MaintenanceView from "./MaintenanceView";
import RuntimeView from "./RuntimeView";
import HealthView from "./HealthView";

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
  "telemetry",
  "retention",
  "erasure",
  "presets",
  "runtime",
  "lanes",
  "maintenance",
  "health",
] as const;

export type SectionId = (typeof SECTION_IDS)[number];

const FILL_SECTIONS: ReadonlySet<SectionId> = new Set<SectionId>(["ontology", "limits", "routing", "credentials", "erasure", "telemetry", "retention", "runtime", "lanes", "maintenance", "health"]);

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
          <h2>{item?.label ?? id}</h2>
          <p className="settings-help">
            This page is not available to your access level: it administers a tenant or the operator
            plane, and your token holds neither.
          </p>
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
        {id === "telemetry" && <TelemetryView />}
        {id === "retention" && <RetentionView />}
        {id === "erasure" && <ErasureView />}
        {id === "presets" && <PresetsSection />}
        {id === "runtime" && <RuntimeView />}
        {id === "lanes" && <LanesView />}
        {id === "maintenance" && <MaintenanceView />}
        {id === "health" && <HealthView />}
      </div>
    </div>
  );
}

// ─── Credentials (RFC AR) — the panel lives in ../components/CredentialsPanel
// (shared with the standalone My Credentials page, RFC CN). ──────────────────


// ─── Presets ─────────────────────────────────────────────────────────────────

function PresetsSection() {
  const [units, setUnits] = useState<PresetUnit[]>([]);
  const [err, setErr] = useState<string | null>(null);
  const [selected, setSelected] = useState<string | null>(null);
  const [yaml, setYaml] = useState<string>("");
  const [yamlBusy, setYamlBusy] = useState(false);

  useEffect(() => {
    listPresets()
      .then((r) => setUnits(r.units ?? []))
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
  }, []);

  const view = async (name: string) => {
    setSelected(name);
    setYamlBusy(true);
    try {
      if (name === "__env__") {
        const r = await getEnvTemplate();
        setYaml(r.env);
      } else {
        const r = await showPreset(name);
        setYaml(r.yaml);
      }
    } catch (e) {
      setYaml("# error: " + (e instanceof Error ? e.message : String(e)));
    } finally {
      setYamlBusy(false);
    }
  };

  return (
    <div className="settings-panel">
      <h2>Embedded presets &amp; bundles</h2>
      <p className="settings-help">
        Config layers shipped inside the binary (RFC AQ). Select them with{" "}
        <code>LOOMCYCLE_PRESETS=base,document-agent</code> as the base of the
        config stack. These are read-only here — copy a unit's YAML to fork it.
      </p>
      {err && <div className="settings-error">{err}</div>}
      <div className="presets-layout">
        <div className="presets-list">
          {units.map((u) => (
            <button
              key={u.name}
              type="button"
              className={"presets-item" + (selected === u.name ? " active" : "")}
              onClick={() => view(u.name)}
            >
              <div className="presets-item-head">
                <code>{u.name}</code>
                <span className={"kind-pill kind-" + u.kind}>{u.kind}</span>
              </div>
              <div className="presets-item-desc">{u.description}</div>
            </button>
          ))}
          <button
            type="button"
            className={"presets-item" + (selected === "__env__" ? " active" : "")}
            onClick={() => view("__env__")}
          >
            <div className="presets-item-head">
              <code>.env.insecure.example</code>
              <span className="kind-pill kind-env">env</span>
            </div>
            <div className="presets-item-desc">
              The non-secret env catalogue (the <code>env-template</code> CLI).
            </div>
          </button>
        </div>
        <div className="presets-viewer">
          {selected ? (
            yamlBusy ? (
              <div className="settings-muted">loading…</div>
            ) : (
              <pre className="settings-code">{yaml}</pre>
            )
          ) : (
            <div className="settings-muted">Select a unit to view its YAML.</div>
          )}
        </div>
      </div>
    </div>
  );
}

