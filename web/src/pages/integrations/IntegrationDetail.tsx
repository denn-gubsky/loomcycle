import { useEffect, useMemo, useState } from "react";
import { listDefVersionsByName, type DefRow } from "../../api";
import { DetailHeader, MetaGrid } from "../../components/console/parts";
import { useIntegrationsT } from "../../i18n/integrations";
import { FAMILIES, newestFirst, shownVersion, type Family, type IntegrationEntry } from "./model";
import { RENDERERS } from "./renderers";

// IntegrationDetail is the Integrations console's right pane for one integration:
// a header (its family, its name, then Edit and Retire on the version shown), the
// version shown — the active one first — and every version, any of which can be
// opened. There is no promote: these families' create and fork promote by default,
// so rolling back is an Edit of an older version with "Promote immediately".

export function IntegrationDetail({
  entry,
  onSelectFamily,
  onEdit,
  onRetire,
  showTenant,
}: {
  entry: IntegrationEntry;
  onSelectFamily: () => void;
  onEdit: (row: DefRow) => void;
  onRetire: (row: DefRow) => void;
  showTenant: boolean;
}) {
  const t = useIntegrationsT();
  const family = FAMILIES.find((f) => f.key === entry.family)!;
  const [versions, setVersions] = useState<DefRow[]>([]);
  const [loading, setLoading] = useState(true);
  const [err, setErr] = useState<string | null>(null);
  const [shownID, setShownID] = useState<string>("");

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setErr(null);
    listDefVersionsByName(family.substrate, entry.name)
      .then((r) => {
        if (cancelled) return;
        setVersions(r.versions ?? []);
        setLoading(false);
      })
      .catch((e: Error) => {
        if (cancelled) return;
        setErr(e.message);
        setLoading(false);
      });
    return () => {
      cancelled = true;
    };
    // The summary's version count and active pointer change after an edit or a
    // retire: read the versions again then.
  }, [family.substrate, entry.name, entry.version_count, entry.active_def_id]);

  const sorted = useMemo(() => newestFirst(versions), [versions]);
  const shown = versions.find((v) => v.def_id === shownID) ?? shownVersion(versions, entry.active_def_id);
  const isActive = (r: DefRow) => r.def_id === entry.active_def_id;

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t(`integrations.family.${family.key}`), onClick: onSelectFamily }, { label: entry.name }]}
        actions={
          shown &&
          !shown.redacted && (
            <>
              <button
                type="button"
                onClick={() => onEdit(shown)}
                title={t("integrations.detail.editTitle", { version: String(shown.version) })}
              >
                {t("integrations.detail.edit", { version: String(shown.version) })}
              </button>
              {!shown.retired && (
                <button
                  type="button"
                  className="danger"
                  onClick={() => onRetire(shown)}
                  title={t("integrations.detail.retireTitle", { version: String(shown.version) })}
                >
                  {t("integrations.detail.retire")}
                </button>
              )}
            </>
          )
        }
      />
      <div className="console-detail-body">
        {err && <div className="settings-error">{t("integrations.detail.loadFailed", { error: err })}</div>}
        {loading && versions.length === 0 && <p className="settings-help">{t("integrations.detail.loading")}</p>}
        {!loading && !err && versions.length === 0 && (
          <p className="settings-help">{t("integrations.detail.noVersions")}</p>
        )}
        {shown && (
          <>
            <div className="integ-summary">
              {/* A version mark, the same in every language. */}
              <span className="console-mark">{`v${shown.version}`}</span>
              {isActive(shown) ? (
                <span className="integ-active">{t("integrations.detail.active")}</span>
              ) : (
                <span className="console-mark console-mark-warn">
                  {t(
                    shown.retired
                      ? "integrations.detail.retired"
                      : entry.active_def_id
                        ? "integrations.detail.notActive"
                        : "integrations.detail.noneActive",
                  )}
                </span>
              )}
              {showTenant && entry.tenant_id && <span className="console-mark">{t("integrations.detail.tenant", { tenant: entry.tenant_id })}</span>}
            </div>
            <MetaGrid
              rows={[
                ["def_id", <code key="id">{shown.def_id}</code>],
                [t("integrations.detail.created"), shown.created_at ? <time dateTime={shown.created_at}>{shown.created_at}</time> : null],
                [t("integrations.detail.createdBy"), shown.created_by_agent_id ?? null],
                [t("integrations.detail.forkedFrom"), parentLabel(shown, versions)],
              ]}
            />
            <div className="console-section-label">{t("integrations.detail.definition")}</div>
            {shown.redacted ? (
              <p className="settings-help">{t("integrations.detail.redacted")}</p>
            ) : (
              RENDERERS[family.key](shown)
            )}
          </>
        )}
        {sorted.length > 1 && (
          <>
            <div className="console-section-label">{t("integrations.detail.versions", { count: sorted.length })}</div>
            <ul className="integ-versions" role="listbox" aria-label={t("integrations.detail.versionsLabel")}>
              {sorted.map((v) => (
                <li key={v.def_id} role="option" aria-selected={v.def_id === shown?.def_id}>
                  <button
                    type="button"
                    className={`integ-version${v.def_id === shown?.def_id ? " selected" : ""}`}
                    onClick={() => setShownID(v.def_id)}
                  >
                    <span className="integ-version-n">{`v${v.version}`}</span>
                    <code>{v.def_id}</code>
                    {isActive(v) && <span className="integ-active">{t("integrations.detail.active")}</span>}
                    {v.retired && <span className="console-mark console-mark-warn">{t("integrations.detail.retired")}</span>}
                    {v.bootstrapped_from_static && <span className="console-mark">{t("integrations.detail.fromYaml")}</span>}
                    <span className="integ-version-when">{v.created_at ? v.created_at.slice(0, 10) : ""}</span>
                  </button>
                </li>
              ))}
            </ul>
            <p className="settings-help">{t("integrations.detail.rollBack")}</p>
          </>
        )}
      </div>
    </div>
  );
}

function parentLabel(row: DefRow, all: DefRow[]): string | null {
  if (!row.parent_def_id) return null;
  const p = all.find((v) => v.def_id === row.parent_def_id);
  return p ? `v${p.version}` : row.parent_def_id;
}

// FamilyOverview is the right pane when a family's section is selected: what the
// family is, its count, and the button that creates one.
export function FamilyOverview({
  family,
  count,
  onCreate,
}: {
  family: Family;
  count: number;
  onCreate: () => void;
}) {
  const t = useIntegrationsT();
  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("integrations.title") }, { label: t(`integrations.family.${family.key}`) }]}
        actions={
          <button type="button" className="console-primary" onClick={onCreate}>
            {t(`integrations.family.${family.key}.new`)}
          </button>
        }
      />
      <div className="console-detail-body">
        <p className="settings-help">{t(`integrations.family.${family.key}.about`)}</p>
        <p className="settings-help">
          {count === 0
            ? t("integrations.overview.none", { tool: family.tool, route: `POST /v1/_${family.substrate}` })
            : t("integrations.overview.some", { count })}
        </p>
      </div>
    </div>
  );
}
