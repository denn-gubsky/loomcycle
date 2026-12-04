import { useEffect, useState } from "react";
import { Navigate, useParams } from "react-router-dom";
import { canSee, grantOf, hasTenantScope as principalHasTenantScope, surfacesOf } from "../lib/visibility";
import { NAV_ITEMS } from "../components/navItems";
import {
  ConfigDeprecations,
  ConfigTeamsResponse,
  HealthResponse,
  PresetUnit,
  getConfigTeams,
  getEnvTemplate,
  getHealth,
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

const FILL_SECTIONS: ReadonlySet<SectionId> = new Set<SectionId>(["ontology", "limits", "routing", "credentials", "erasure", "telemetry", "retention", "runtime", "lanes", "maintenance"]);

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
        {id === "health" && <HealthSection />}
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

// ─── Health ──────────────────────────────────────────────────────────────────

function HealthSection() {
  const [health, setHealth] = useState<HealthResponse | null>(null);
  const [teams, setTeams] = useState<ConfigTeamsResponse | null>(null);
  const [err, setErr] = useState<string | null>(null);

  const refresh = async () => {
    try {
      setHealth(await getHealth());
      setErr(null);
    } catch (e) {
      setErr(e instanceof Error ? e.message : String(e));
    }
    try {
      setTeams(await getConfigTeams());
    } catch {
      // An older server has no such route: the panel shows liveness alone.
      setTeams(null);
    }
  };

  useEffect(() => {
    refresh();
  }, []);

  return (
    <div className="settings-panel">
      <h2>Health</h2>
      <p className="settings-help">
        Liveness + the running binary version (the <code>health</code> /{" "}
        <code>doctor</code> CLIs). For deeper checks (provider keys, storage), run{" "}
        <code>loomcycle doctor</code> where the binary is available.
      </p>
      {err && <div className="settings-error">{err}</div>}
      {health && (
        <table className="settings-table">
          <tbody>
            <tr>
              <td>status</td>
              <td>
                <span className={"status-pill status-" + (health.ok ? "ok" : "warn")}>
                  {health.ok ? "ok" : "degraded"}
                </span>
              </td>
            </tr>
            <tr>
              <td>version</td>
              <td>
                <code>{health.version || "unknown"}</code>
              </td>
            </tr>
          </tbody>
        </table>
      )}
      {teams && teams.teams.length > 0 && <ConfigTeamsTable teams={teams} />}
      {teams?.deprecations && <DeprecationsList deprecations={teams.deprecations} />}
      <button type="button" className="ghost-btn" onClick={refresh}>
        refresh
      </button>
    </div>
  );
}

// ConfigTeamsTable lists the teams of the server's configuration (RFC GS) and
// whether each was written into the shared tier. The boot only logs a name
// conflict or a refused team; this is where an operator sees one later.
// DeprecationsList shows what v1.172.0 removed that stored definitions still
// name (RFC GW P15 Q3): the runs on this replica whose definition named a
// removed tool or field and ran without it. The config list is empty on a
// v1.172.0 server (a config naming a removed item does not load) and is shown
// only if a server sends lines. Nothing when neither has any.
function DeprecationsList({ deprecations }: { deprecations: ConfigDeprecations }) {
  const config = deprecations.config ?? [];
  const runs = deprecations.runs ?? [];
  if (config.length === 0 && runs.length === 0) return null;
  return (
    <>
      <h3>Removed items still named by stored definitions</h3>
      <p className="settings-help">
        These were removed in v1.172.0. A run whose definition names one runs without it; fork the definition
        without it. <code>docs/MIGRATING-FROM-BASH.md</code> maps each to its replacement.
      </p>
      {config.length > 0 && (
        <ul className="deprecations-config">
          {config.map((line) => (
            <li key={line}>{line}</li>
          ))}
        </ul>
      )}
      {runs.length > 0 && (
        <table className="settings-table deprecations-runs">
          <tbody>
            {runs.map((r) => (
              <tr key={r.kind + ":" + r.name}>
                <td>
                  <code>{r.name}</code>
                </td>
                <td>
                  {r.count} {r.count === 1 ? "run" : "runs"} on this replica
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </>
  );
}

function ConfigTeamsTable({ teams }: { teams: ConfigTeamsResponse }) {
  return (
    <>
      <h3>Configured teams</h3>
      {teams.reconcile_error && <div className="settings-error">{teams.reconcile_error}</div>}
      <table className="settings-table">
        <tbody>
          {teams.teams.map((t) => (
            <tr key={t.name}>
              <td>
                <code>{t.name}</code>
              </td>
              <td>
                <span className={"status-pill status-" + (t.status === "written" ? "ok" : "warn")}>
                  {t.status.replace("_", " ")}
                </span>
                {t.detail && <div className="settings-help">{t.detail}</div>}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}
