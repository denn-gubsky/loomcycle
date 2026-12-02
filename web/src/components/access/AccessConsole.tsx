import { useEffect, useState } from "react";
import { getAclCatalog } from "../../api";
import { aclModeText } from "../../lib/aclAccess";
import type { AclCatalog } from "../../lib/aclRules";
import { useFocusTenant, usePrincipal } from "../Layout";
import ErrorNotice from "../ErrorNotice";
import BindingsTab from "./BindingsTab";
import PoliciesTab from "./PoliciesTab";
import SimulatorTab from "./SimulatorTab";

// AccessConsole — the access-control pages of /access (RFC EZ §4): who is in
// which group, the rule lists, which list binds to whom, and a simulator to ask
// the engine a question before (or after) changing any of it. Confined to the
// caller's tenant by the server; an admin works in the topbar's focused tenant.
//
// The section comes from the URL (the left nav lists each one), and the console
// stays mounted while it changes, so a policy draft sent to the simulator
// survives the move between the two pages.

// Groups is its own two-pane console (GroupsTab), not a tab of this one.
export type AccessTab = "policies" | "bindings" | "simulator";

export const ACCESS_TAB_LABELS: Record<AccessTab, string> = {
  policies: "Policies",
  bindings: "Bindings",
  simulator: "Simulator",
};

export default function AccessConsole({ tab, onTab }: { tab: AccessTab; onTab: (t: AccessTab) => void }) {
  const principal = usePrincipal();
  const focusTenant = useFocusTenant();
  // Admin's ?tenant= focus; a tenant operator is confined server-side and the
  // parameter is ignored for it.
  const tenant = principal?.is_admin && focusTenant ? focusTenant : undefined;
  const [catalog, setCatalog] = useState<AclCatalog | null>(null);
  const [catalogErr, setCatalogErr] = useState<unknown>(null);
  const [draft, setDraft] = useState("");
  const [useDraft, setUseDraft] = useState(false);

  useEffect(() => {
    setCatalogErr(null);
    getAclCatalog(tenant)
      .then(setCatalog)
      .catch((e) => setCatalogErr(e));
  }, [tenant]);

  // Without a focus the server acts in the caller's own tenant; open mode has no
  // principal, so that is the shared "" tenant (/v1/_me's "default" there is
  // synthetic).
  const tenantLabel = tenant ?? (principal?.open_mode ? "" : principal?.tenant_id ?? "");
  const onSimulate = (yaml: string) => {
    setDraft(yaml);
    setUseDraft(true);
    onTab("simulator");
  };

  // Policies is a two-pane console that fills the page; the others are settings
  // panels in the centred column. Both render from this one component, so the
  // draft sent to the simulator survives the move.
  if (tab === "policies") {
    const m = aclModeText(principal?.acl_mode);
    return (
      <PoliciesTab
        tenant={tenant}
        catalog={catalog}
        onSimulate={onSimulate}
        title={
          <>
            <span className="settings-muted" title={m.sentence}>
              tenant <code>{tenantLabel || "(shared)"}</code> · mode <code>{m.label}</code>
            </span>
            <ErrorNotice error={catalogErr} />
          </>
        }
      />
    );
  }

  return (
    <div className="settings-view">
      <div className="settings-body">
        <AccessConsoleFrame mode={principal?.acl_mode} tenantLabel={tenantLabel} tab={tab} catalogErr={catalogErr}>
          {tab === "bindings" && <BindingsTab tenant={tenant} />}
          {tab === "simulator" && (
            <SimulatorTab tenant={tenant} catalog={catalog} draft={draft} onDraft={setDraft} useDraft={useDraft} onUseDraft={setUseDraft} />
          )}
        </AccessConsoleFrame>
      </div>
    </div>
  );
}

// AccessConsoleFrame is the console's chrome — the section's title, the mode
// line, the tenant it acts in — separate from the data so it renders statically.
export function AccessConsoleFrame({
  mode,
  tenantLabel,
  tab,
  catalogErr,
  children,
}: {
  mode?: string;
  tenantLabel?: string;
  tab: AccessTab;
  catalogErr?: unknown;
  children?: React.ReactNode;
}) {
  const m = aclModeText(mode);
  return (
    <div className="settings-panel acl-console">
      <h2>Access · {ACCESS_TAB_LABELS[tab]}</h2>
      <p className="settings-help">
        Groups of users, rule lists that allow or deny actions on resources, and the bindings that attach a list to a user, a group, a
        token or the whole tenant. A run gets the agent’s own permissions narrowed by its caller’s rules.
      </p>
      <div className="acl-mode">
        <span className="acl-mode-label">
          mode <code>{m.label}</code>
        </span>
        <span>{m.sentence}</span>
      </div>
      {tenantLabel !== undefined && (
        <div className="settings-muted acl-tenant">
          tenant: <code>{tenantLabel || "(shared)"}</code>
        </div>
      )}
      <ErrorNotice error={catalogErr} />
      {children}
    </div>
  );
}
