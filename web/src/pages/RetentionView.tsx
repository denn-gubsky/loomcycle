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

// RetentionView (/retention) reports what the background sweeper removes, and when,
// as the two-pane console of the other pages: the data families on the left, each
// with what its mode does and how much matches; the selected family on the right.
// It only reports: the settings live in the operator's yaml, and a form that deleted
// data without a preview would be the wrong control. This is the preview.
export default function RetentionView() {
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

  const families = useMemo(() => (rep ? retentionFamilies(rep) : []), [rep]);
  const selected = families.find((f) => f.key === selectedKey);

  // Open on the first family that removes something: that is the one to read first.
  useEffect(() => {
    if (selected || families.length === 0) return;
    setSelectedKey((families.find((f) => familyEffect(f.mode) !== "inert") ?? families[0]!).key);
  }, [families, selected]);

  const sweeper = rep
    ? rep.enabled
      ? `sweeper on, every ${Math.round(rep.interval_ms / 60_000)} min`
      : "sweeper OFF"
    : loading
      ? "loading…"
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
            title="Reload the report"
            aria-label="Reload the report"
          >
            ↻
          </button>
          <CollapseButton label="family list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        {families.length === 0 ? (
          <p className="console-tree-note">{loading ? "loading…" : "no report"}</p>
        ) : (
          <ul className="etree" role="tree" aria-label="Retention families" onKeyDown={treeKeyDown}>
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
                  title={`${f.label}: ${f.mode}${effect !== "inert" ? `, older than ${ageText(f.maxAgeMs)}` : ""}`}
                  marks={
                    <span className="etree-marks">
                      {exportMisconfigured(f.mode, rep?.export_dir) && (
                        <span className="console-warn-mark" title="exports nowhere: no export directory is configured">
                          !
                        </span>
                      )}
                      <span
                        className={effect === "inert" ? "console-mark" : "console-mark console-mark-warn"}
                        title={f.mode}
                      >
                        {effectLabel(f.mode, effect)}
                        {effect !== "inert" && ` · ${ageText(f.maxAgeMs)}`}
                      </span>
                    </span>
                  }
                  count={
                    f.purgeable !== undefined ? (
                      <span
                        className={removing ? "etree-count retention-removing" : "etree-count"}
                        title={countMeaning(f.mode, f.purgeable)}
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
        <h2>Retention</h2>
        <span className="settings-muted">what the background sweeper removes, and when · set in the yaml</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      {/* Without this an operator who edited the yaml and reloaded reads the old
          values here and concludes the edit was lost, or that the new ones run. */}
      {rep?.pending_restart && (
        <div className="settings-warning">
          The yaml now asks for different retention settings. They take effect at the next restart; until then the
          sweeper runs with what this page shows.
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
        leftRail={<PaneRail label="family list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {rep && selected ? (
            <FamilyDetail family={selected} rep={rep} />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: "Retention" }]} />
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
  return (
    <p className="settings-help">
      What the background sweeper is configured to remove, and when. This page reports; the settings themselves live in
      the operator&rsquo;s yaml — a form that deleted data without a preview would be the wrong control, and this is
      the preview.
    </p>
  );
}

const EFFECT_TEXT: Record<string, string> = {
  inert: "nothing is removed",
  deletes: "deletes",
  "exports-then-deletes": "exports, then deletes",
};

function FamilyDetail({ family: f, rep }: { family: RetentionFamilyRow; rep: RetentionReport }) {
  const effect = rowEffect(f);
  // The report names every definition type, most at 0; only those with matches say anything.
  const byType = Object.entries(f.byType ?? {})
    .filter(([, n]) => n > 0)
    .sort(([a], [b]) => a.localeCompare(b));
  return (
    <div className="console-detail">
      <DetailHeader crumbs={[{ label: "Retention" }, { label: f.label }]} />
      <div className="console-detail-body">
        <MetaGrid
          rows={[
            [
              "mode",
              <span key="m">
                <code>{f.mode}</code> · {EFFECT_TEXT[effect]}
                {f.deleteOnly && effect === "deletes" && familyEffect(f.mode) === "exports-then-deletes" && " (internal chats are never exported)"}
              </span>,
            ],
            ["age", effect !== "inert" ? `older than ${ageText(f.maxAgeMs)}` : null],
            ["keeps", f.keepLastN ? `the newest ${f.keepLastN} version${f.keepLastN === 1 ? "" : "s"} of each` : null],
            // The count NEVER stands alone — see lib/retention for why a bare number
            // beside an `off` family reads as a countdown.
            ["matching", f.purgeable !== undefined ? countMeaning(f.mode, f.purgeable) : rep.admin ? null : "not shown to you"],
            ["by type", byType.length > 0 ? byType.map(([t, n]) => `${t} ${n}`).join(" · ") : null],
            ["exports to", effect === "exports-then-deletes" && rep.export_dir ? <code key="d">{rep.export_dir}</code> : null],
            ["sweeper", rep.enabled ? `on, every ${Math.round(rep.interval_ms / 60_000)} min` : "OFF"],
          ]}
        />
        {exportMisconfigured(f.mode, rep.export_dir) && (
          <div className="settings-error">
            exports nowhere — no export directory is configured, so the sweeper refuses this family and nothing is
            removed
          </div>
        )}
        {!rep.enabled && (
          <div className="settings-warning">
            The sweeper is off: nothing is removed on any schedule, whatever this family&rsquo;s mode says.
          </div>
        )}
        <p className="settings-help">{f.about}</p>
        {!rep.admin && (
          <p className="settings-muted">
            Counts are admin-only, so this shows the configuration without them — an absent number here means &ldquo;not
            shown to you&rdquo;, never zero.
          </p>
        )}
        <div className="console-section-label">about this page</div>
        <RetentionAbout />
      </div>
    </div>
  );
}
