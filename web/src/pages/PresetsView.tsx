import { Suspense, lazy, useEffect, useMemo, useState } from "react";
import { getEnvTemplate, listPresets, type PresetUnit, showPreset } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { ENV_UNIT, groupUnits, lineCount, selectHint, unitLabel } from "./presets/model";
import { useSystemT } from "../i18n/system";

// The code editor is CodeMirror: loaded when a unit is first shown, not with the page.
const CodeEditor = lazy(() => import("@loomcycle/code-editor").then((m) => ({ default: m.CodeEditor })));

// PresetsView (/presets) shows the config units embedded in the binary (RFC AQ)
// and the non-secret env template, as the two-pane console of the other pages:
// the units grouped by kind on the left; the selected one on the right, with how
// to select it and its YAML, read-only. They are read-only here; copy one to fork it.

const LS_SELECTED = "loomcycle.presets.selected";

// A unit's text as the detail pane holds it: loaded, failed, or on its way.
type UnitText = { text: string } | { error: string } | "loading";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export default function PresetsView() {
  const t = useSystemT();
  const [units, setUnits] = useState<PresetUnit[] | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [selectedName, setSelectedName] = useState<string | null>(() => localStorage.getItem(LS_SELECTED));
  const [folded, setFolded] = useState<Set<string>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.presets.collapsed.tree");
  // The binary's units never change while it runs, so each is read once.
  const [texts, setTexts] = useState<Record<string, UnitText>>({});

  useEffect(() => {
    listPresets()
      .then((r) => setUnits(r.units ?? []))
      .catch((e) => {
        setErr(errText(e));
        setUnits([]);
      });
  }, []);

  const groups = useMemo(() => groupUnits(units ?? [], t), [units, t]);
  const all = useMemo(() => groups.flatMap((g) => g.units), [groups]);
  const selected = all.find((u) => u.name === selectedName);

  // Open on the first unit, once the list is in.
  useEffect(() => {
    if (units === null || selected) return;
    setSelectedName(all[0]?.name ?? null);
  }, [units, selected, all]);

  useEffect(() => {
    if (selectedName) localStorage.setItem(LS_SELECTED, selectedName);
  }, [selectedName]);

  const text = selected ? texts[selected.name] : undefined;
  useEffect(() => {
    if (!selected || text) return;
    const name = selected.name;
    setTexts((m) => ({ ...m, [name]: "loading" }));
    const load = name === ENV_UNIT ? getEnvTemplate().then((r) => r.env) : showPreset(name).then((r) => r.yaml);
    load
      .then((body) => setTexts((m) => ({ ...m, [name]: { text: body } })))
      .catch((e) => setTexts((m) => ({ ...m, [name]: { error: errText(e) } })));
  }, [selected, text]);

  const toggle = (key: string) =>
    setFolded((f) => {
      const n = new Set(f);
      if (n.has(key)) n.delete(key);
      else n.add(key);
      return n;
    });

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <span className="console-tree-count">
          {units === null ? t("system.common.loading") : t("system.presets.count", { count: units.length })}
        </span>
        <div className="console-toolbar-actions">
          <CollapseButton label={t("system.presets.list")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label={t("system.presets.title")} onKeyDown={treeKeyDown}>
          {groups.map((g) => (
            <TreeItem
              key={g.key}
              depth={0}
              expandable
              expanded={!folded.has(g.key)}
              onToggle={() => toggle(g.key)}
              selected={false}
              onSelect={() => toggle(g.key)}
              tabbable={false}
              name={g.label}
              count={<span className="etree-count">{g.units.length}</span>}
            >
              {g.units.map((u) => {
                const isSel = u.name === selected?.name;
                return (
                  <TreeItem
                    key={u.name}
                    depth={1}
                    expandable={false}
                    expanded={false}
                    onToggle={() => {}}
                    selected={isSel}
                    onSelect={() => setSelectedName(u.name)}
                    tabbable={isSel}
                    name={unitLabel(u.name)}
                    title={u.description}
                  />
                );
              })}
            </TreeItem>
          ))}
        </ul>
      </div>
    </div>
  );

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("system.presets.title")}</h2>
        <span className="settings-muted">{t("system.presets.subtitle")}</span>
      </div>
      {err && <div className="settings-error">{err}</div>}
      <Splitter
        className="console-split"
        defaultLeftWidth={280}
        minLeftWidth={200}
        minRightWidth={420}
        storageKey="loomcycle.split.presets"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("system.presets.list")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {selected ? (
            <UnitDetail unit={selected} text={text} />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: t("system.presets.title") }]} />
              <div className="console-detail-body">
                <PresetsAbout />
              </div>
            </div>
          )}
        </div>
      </Splitter>
    </div>
  );
}

function PresetsAbout() {
  const t = useSystemT();
  return (
    <p className="settings-help">
      {t.rich("system.presets.about", {
        presets: <code>{/* i18n-allow: config key */}presets:</code>,
        yaml: <code>{/* i18n-allow: file name */}loomcycle.yaml</code>,
        env: <code>{/* i18n-allow: env var */}LOOMCYCLE_PRESETS</code>,
      })}
    </p>
  );
}

function UnitDetail({ unit, text }: { unit: PresetUnit; text: UnitText | undefined }) {
  const t = useSystemT();
  const [copied, setCopied] = useState<"idle" | "copied" | "error">("idle");
  useEffect(() => setCopied("idle"), [unit.name]);
  const loaded = text && text !== "loading" && "text" in text ? text.text : null;
  const isEnv = unit.name === ENV_UNIT;
  const hint = selectHint(unit);

  const copy = async () => {
    if (loaded === null) return;
    try {
      await navigator.clipboard.writeText(loaded);
      setCopied("copied");
    } catch {
      setCopied("error");
    }
    setTimeout(() => setCopied("idle"), 1200);
  };

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={[{ label: t("system.presets.title") }, { label: unitLabel(unit.name) }]}
        actions={
          <button
            type="button"
            className="console-btn"
            onClick={() => void copy()}
            disabled={loaded === null}
            title={isEnv ? t("system.presets.copyEnvTitle") : t("system.presets.copyYamlTitle")}
          >
            {copied === "copied"
              ? t("system.common.copied")
              : copied === "error"
                ? t("system.common.copyFailed")
                : t("system.common.copy")}
          </button>
        }
      />
      <div className="console-detail-body presets-detail-body">
        <MetaGrid
          rows={[
            [t("system.presets.meta.kind"), isEnv ? t("system.presets.envTemplate") : <code key="k">{unit.kind}</code>],
            [t("system.presets.meta.about"), unit.description || null],
            [t("system.presets.meta.select"), hint ? <code key="s">{hint}</code> : null],
            [
              t("system.presets.meta.use"),
              isEnv ? <span key="u">{t.rich("system.presets.envUse", { file: <code>{/* i18n-allow: file name */}.env.insecure</code> })}</span> : null,
            ],
            [t("system.presets.meta.lines"), loaded !== null ? String(lineCount(loaded)) : null],
          ]}
        />
        {text === undefined || text === "loading" ? (
          <p className="settings-muted">{t("system.common.loading")}</p>
        ) : "error" in text ? (
          <div className="settings-error">{text.error}</div>
        ) : (
          <Suspense fallback={<pre className="settings-code presets-code">{text.text}</pre>}>
            <CodeEditor
              key={unit.name}
              className="presets-code"
              value={text.text}
              onChange={() => {}}
              language={isEnv ? "text" : "yaml"}
              readOnly
              ariaLabel={t("system.presets.editorLabel", { name: unitLabel(unit.name) })}
            />
          </Suspense>
        )}
      </div>
    </div>
  );
}
