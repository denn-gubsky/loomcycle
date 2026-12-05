import { useEffect, useState } from "react";
import { getAclCatalog } from "../../api";
import { aclModeText } from "../../lib/aclAccess";
import type { AclCatalog } from "../../lib/aclRules";
import { useFocusTenant, usePrincipal } from "../Layout";
import ErrorNotice from "../ErrorNotice";
import BindingsTab from "./BindingsTab";
import PoliciesTab from "./PoliciesTab";
import SimulatorTab from "./SimulatorTab";
import { useAccessT } from "../../i18n/access";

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

  // Every section is a two-pane console that fills the page. Both render from this one component, so the
  // draft sent to the simulator survives the move.
  const title = (
    <>
      <AccessTitle mode={principal?.acl_mode} tenantLabel={tenantLabel} />
      <ErrorNotice error={catalogErr} />
    </>
  );
  if (tab === "policies") return <PoliciesTab tenant={tenant} catalog={catalog} onSimulate={onSimulate} title={title} />;
  if (tab === "bindings") return <BindingsTab tenant={tenant} title={title} />;

  return (
    <SimulatorTab
      tenant={tenant}
      catalog={catalog}
      draft={draft}
      onDraft={setDraft}
      useDraft={useDraft}
      onUseDraft={setUseDraft}
      title={title}
    />
  );
}

// AccessTitle is the access pages' title line beside the page name: the tenant
// the page acts in and the access-control mode, with the mode's sentence on hover.
export function AccessTitle({ mode, tenantLabel }: { mode?: string; tenantLabel: string }) {
  const t = useAccessT();
  const m = aclModeText(mode, t);
  return (
    <span className="settings-muted" title={m.sentence}>
      {t.rich("access.acl.title.line", {
        tenant: <code>{tenantLabel || t("access.acl.title.shared")}</code>,
        mode: <code>{m.label}</code>,
      })}
    </span>
  );
}
