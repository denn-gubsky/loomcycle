import { useEffect, useMemo, useState } from "react";
import { getRetentionReport, type RetentionReport } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import {
  ageText,
  countMeaning,
  effectLabel,
  exportMisconfigured,
  familyEffect,
  retentionFamilies,
  rowEffect,
  type RetentionFamilyRow,
} from "../lib/retention";
import { useSystemT } from "../i18n/system";

// RetentionView (/retention) reports what the background sweeper removes, and when,
// as the two-pane console of the other pages: the data families on the left, each
// with what its mode does and how much matches; the selected family on the right.
// It only reports: the settings live in the operator's yaml, and a form that deleted
// data without a preview would be the wrong control. This is the preview.
export default function RetentionView() {
  const t = useSystemT();
  const [rep, setRep] = useState<RetentionReport | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);
  const [selectedKey, setSelectedKey] = useState<string | null>(null);
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.retention.collapsed.tree");

  const load = () => {
    setLoading(true);
    getRetentionReport()
      .then((r) => {
        setRep(r);
        setErr(null);
      })
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)))
      .finally(() => setLoading(false));
  };
  useEffect(load, []);

  const families = useMemo(() => (rep ? retentionFamilies(rep, t) : []), [rep, t]);
  const selected = families.find((f) => f.key === selectedKey);

  // Open on the first family that removes something: that is the one to read first.
  useEffect(() => {
    if (selected || families.length === 0) return;
    setSelectedKey((families.find((f) => familyEffect(f.mode) !== "inert") ?? families[0]!).key);
  }, [families, selected]);

  const sweeper = rep
    ? rep.enabled
      ? t("system.retention.sweeperOn", { minutes: Math.round(rep.interval_ms / 60_000) })
      : t("system.retention.sweeperOff")
    : loading
      ? t("system.common.loading")
      : "";

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className={rep && !rep.enabled ? "console-tree-count retention-off" : "console-tree-count"}>{sweeper}</span>
        <div className="console-toolbar-actions">
          <button
            type="button"
            className="console-btn console-icon-btn"
            onClick={load}
            disabled={loading}
            title={t("system.retention.reload")}
            aria-label={t("system.retention.reload")}
          >
            ↻
          </button>
          <CollapseButton label={t("system.retention.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {families.length === 0 ? (
          <p className="console-tree-note">{loading ? t("system.common.loading") : t("system.retention.noReport")}</p>
        ) : (
          <ul className="etree" role="tree" aria-label={t("system.retention.families")} onKeyDown={treeKeyDown}>
            {families.map((f) => {
              const isSel = f.key === selectedKey;
              const effect = rowEffect(f);
              const removing = effect !== "inert" && (f.purgeable ?? 0) > 0;
              return (
                <TreeItem
                  key={f.key}
                  depth={0}
                  expandable={false}
                  expanded={false}
                  onToggle={() => {}}
                  selected={isSel}
                  onSelect={() => setSelectedKey(f.key)}
                  tabbable={isSel}
                  name={f.label}
                  title={
                    effect !== "inert"
                      ? t("system.retention.rowTitleAge", { label: f.label, mode: f.mode, age: ageText(f.maxAgeMs, t) })
                      : t("system.retention.rowTitle", { label: f.label, mode: f.mode })
                  }
                  marks={
                    <span className="etree-marks">
                      {exportMisconfigured(f.mode, rep?.export_dir) && (
                        <span className="console-warn-mark" title={t("system.retention.exportsNowhereTitle")}>
                          !
                        </span>
                      )}
                      <span
                        className={effect === "inert" ? "console-mark" : "console-mark console-mark-warn"}
                        title={f.mode}
                      >
                        {effectLabel(f.mode, effect, t)}
                        {effect !== "inert" && ` · ${ageText(f.maxAgeMs, t)}`}
                      </span>
                    </span>
                  }
                  count={
                    f.purgeable !== undefined ? (
                      <span
                        className={removing ? "etree-count retention-removing" : "etree-count"}
                        title={countMeaning(f.mode, f.purgeable, t)}
                      >
                        {f.purgeable}
                      </span>
                    ) : undefined
                  }
                />
              );
            })}
          </ul>
        )}
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.retention.title")}</h2>
        <span className="settings-muted">{t("system.retention.subtitle")}</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      {/* Without this an operator who edited the yaml and reloaded reads the old
          values here and concludes the edit was lost, or that the new ones run. */}
      {rep?.pending_restart && (
        <div className="settings-warning">
          {t("system.retention.pendingRestart")}
        </div>
      )}
      <Splitter
        className="console-split"
        defaultLeftWidth={360}
        minLeftWidth={260}
        minRightWidth={380}
        storageKey="loomcycle.split.retention"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.retention.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {rep && selected ? (
            <FamilyDetail family={selected} rep={rep} />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: t("system.retention.title") }]} />
              <div className="console-detail-body">
                <RetentionAbout />
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function RetentionAbout() {
  const t = useSystemT();
  return <p className="settings-help">{t("system.retention.about")}</p>;
}

const EFFECT_TEXT = {
  inert: "system.retention.effectText.inert",
  deletes: "system.retention.effectText.deletes",
  "exports-then-deletes": "system.retention.effectText.exportsThenDeletes",
} as const;

function FamilyDetail({ family: f, rep }: { family: RetentionFamilyRow; rep: RetentionReport }) {
  const t = useSystemT();
  const effect = rowEffect(f);
  // The report names every definition type, most at 0; only those with matches say anything.
  const byType = Object.entries(f.byType ?? {})
    .filter(([, n]) => n > 0)
    .sort(([a], [b]) => a.localeCompare(b));
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: t("system.retention.title") }, { label: f.label }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [
              t("system.retention.meta.mode"),
              <span key="m">
                <code>{f.mode}</code> · {t(EFFECT_TEXT[effect])}
                {f.deleteOnly &&
                  effect === "deletes" &&
                  familyEffect(f.mode) === "exports-then-deletes" &&
                  ` ${t("system.retention.internalNeverExported")}`}
              </span>,
            ],
            [t("system.retention.meta.age"), effect !== "inert" ? t("system.retention.olderThan", { age: ageText(f.maxAgeMs, t) }) : null],
            [t("system.retention.meta.keeps"), f.keepLastN ? t("system.retention.keepsNewest", { count: f.keepLastN }) : null],
            // The count NEVER stands alone — see lib/retention for why a bare number
            // beside an `off` family reads as a countdown.
            [
              t("system.retention.meta.matching"),
              f.purgeable !== undefined
                ? countMeaning(f.mode, f.purgeable, t)
                : rep.admin
                  ? null
                  : t("system.retention.notShown"),
            ],
            [t("system.retention.meta.byType"), byType.length > 0 ? byType.map(([type, n]) => `${type} ${n}`).join(" · ") : null],
            [
              t("system.retention.meta.exportsTo"),
              effect === "exports-then-deletes" && rep.export_dir ? <code key="d">{rep.export_dir}</code> : null,
            ],
            [
              t("system.retention.meta.sweeper"),
              rep.enabled
                ? t("system.retention.on", { minutes: Math.round(rep.interval_ms / 60_000) })
                : t("system.retention.off"),
            ],
          ]}
        />
        {exportMisconfigured(f.mode, rep.export_dir) && (
          <div className="settings-error">
            {t("system.retention.exportsNowhere")}
          </div>
        )}
        {!rep.enabled && (
          <div className="settings-warning">
            {t("system.retention.sweeperOffWarning")}
          </div>
        )}
        <p className="settings-help">{f.about}</p>
        {!rep.admin && (
          <p className="settings-muted">
            {t("system.retention.adminOnly")}
          </p>
        )}
        <div className="console-section-label">{t("system.retention.aboutLabel")}</div>
        <RetentionAbout />
      </div>
    </div>
  );
}
