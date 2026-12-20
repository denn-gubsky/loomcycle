import { useEffect, useState, useSyncExternalStore } from "react";
import { Building2 } from "lucide-react";
import { type MyTenant, enterTenant, listMyTenants } from "../api";
import { getTenantRefusal, onTenantRefusal, switchTenant, type TenantRefusal } from "../lib/uiTenant";
import { useWebT } from "../i18n";

// Goes to a tenant and loads the UI there. The picked user is dropped: user
// ids do not carry across tenants.
function goToTenant(tenant: string): Promise<void> {
  return switchTenant(async () => {
    await enterTenant(tenant);
    localStorage.removeItem("loomcycle.userId");
  });
}

// GuestTenantSelect lists the tenants the person may work in: their own and
// each that admitted them as a guest. Nothing with only one, which is everyone
// on a deployment without guests. A native select, like LanguageMenu.
export function GuestTenantSelect({
  tenants,
  current,
  failed,
  busy,
  onPick,
}: {
  tenants: MyTenant[];
  current: string;
  failed: boolean;
  busy: boolean;
  onPick: (tenant: string) => void;
}) {
  const t = useWebT();
  if (tenants.length < 2) return null;
  return (
    <span className="language-menu guest-tenant-menu">
      <label htmlFor="guest_tenant" className="language-menu-icon">
        <Building2 size={16} aria-hidden="true" />
      </label>
      <select
        id="guest_tenant"
        aria-label={t("shell.guest.label")}
        title={t("shell.guest.title")}
        value={current}
        disabled={busy}
        onChange={(e) => onPick(e.target.value)}
      >
        {tenants.map((x) => (
          <option key={x.tenant_id} value={x.tenant_id}>
            {x.home
              ? t("shell.guest.home", { tenant: x.tenant_id })
              : t("shell.guest.guest", { tenant: x.tenant_id })}
          </option>
        ))}
      </select>
      {failed && (
        <span className="picker-err" role="alert">
          {t("shell.guest.failed")}
        </span>
      )}
    </span>
  );
}

export default function GuestTenantMenu({ current }: { current: string }) {
  const [tenants, setTenants] = useState<MyTenant[]>([]);
  const [failed, setFailed] = useState(false);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    let cancelled = false;
    // Without the list there is nothing to offer, and the page works as it is.
    listMyTenants()
      .then((l) => !cancelled && setTenants(l))
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, []);
  const pick = (tenant: string) => {
    setFailed(false);
    setBusy(true);
    goToTenant(tenant).catch(() => {
      setFailed(true);
      setBusy(false);
    });
  };
  return <GuestTenantSelect tenants={tenants} current={current} failed={failed} busy={busy} onPick={pick} />;
}

// TenantRefusedNotice says why this page stopped working, and what to do.
export function TenantRefusedNotice({ refusal, onAct }: { refusal: TenantRefusal | null; onAct: () => void }) {
  const t = useWebT();
  if (refusal === null) return null;
  const ended = refusal === "guest_access_ended";
  return (
    <div className="open-mode-banner" role="alert">
      {ended ? t("banner.guest.ended") : t("banner.guest.switched")}{" "}
      <button type="button" className="manual-btn" onClick={onAct}>
        {ended ? t("banner.guest.goHome") : t("banner.guest.reload")}
      </button>
    </div>
  );
}

export function TenantRefusedBanner() {
  const refusal = useSyncExternalStore(onTenantRefusal, getTenantRefusal, getTenantRefusal);
  const act = () => {
    if (refusal === "tenant_switched") {
      window.location.assign("/ui/");
      return;
    }
    goToTenant("").catch(() => window.location.assign("/ui/login"));
  };
  return <TenantRefusedNotice refusal={refusal} onAct={act} />;
}
