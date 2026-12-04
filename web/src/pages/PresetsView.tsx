import { Suspense, lazy, useEffect, useMemo, useState } from "react";
import { getEnvTemplate, listPresets, type PresetUnit, showPreset } from "../api";
import Splitter from "../components/Splitter";
import { CollapseButton, DetailHeader, MetaGrid, PaneRail, TreeItem, treeKeyDown, usePersistedFlag } from "../components/console/parts";
import { ENV_UNIT, groupUnits, lineCount, selectHint, unitLabel } from "./presets/model";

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

  const groups = useMemo(() => groupUnits(units ?? []), [units]);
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
      .then((t) => setTexts((m) => ({ ...m, [name]: { text: t } })))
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
          {units === null ? "loading…" : `${units.length} unit${units.length === 1 ? "" : "s"}`}
        </span>
        <div className="console-toolbar-actions">
          <CollapseButton label="unit list" onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-tree-box">
        <ul className="etree" role="tree" aria-label="Presets" onKeyDown={treeKeyDown}>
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
        <h2>Presets</h2>
        <span className="settings-muted">config layers built into the binary · read-only, copy one to fork it</span>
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
        leftRail={<PaneRail label="unit list" onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">
          {selected ? (
            <UnitDetail unit={selected} text={text} />
          ) : (
            <div className="console-detail">
              <DetailHeader crumbs={[{ label: "Presets" }]} />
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
  return (
    <p className="settings-help">
      Presets and bundles are config built into the binary (RFC AQ). The <code>presets:</code> line of{" "}
      <code>loomcycle.yaml</code>, or <code>LOOMCYCLE_PRESETS</code> when set, selects them as the base of the config
      stack, and anything in <code>loomcycle.yaml</code> is merged over them key by key. A preset supplies the agents
      and the model routing; a bundle adds agents to one.
    </p>
  );
}

function UnitDetail({ unit, text }: { unit: PresetUnit; text: UnitText | undefined }) {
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
        crumbs={[{ label: "Presets" }, { label: unitLabel(unit.name) }]}
        actions={
          <button
            type="button"
            className="console-btn"
            onClick={() => void copy()}
            disabled={loaded === null}
            title={isEnv ? "Copy the env template" : "Copy the YAML, to fork it in your own config"}
          >
            {copied === "copied" ? "Copied" : copied === "error" ? "Copy failed" : "Copy"}
          </button>
        }
      />
      <div className="console-detail-body presets-detail-body">
        <MetaGrid
          rows={[
            ["kind", unit.kind === "env" ? "env template" : unit.kind],
            ["about", unit.description || null],
            ["select", hint ? <code key="s">{hint}</code> : null],
            ["use", isEnv ? <span key="u">copy it to <code>.env.insecure</code> and set what you need; it holds no secret</span> : null],
            ["lines", loaded !== null ? String(lineCount(loaded)) : null],
          ]}
        />
        {text === undefined || text === "loading" ? (
          <p className="settings-muted">loading…</p>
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
              ariaLabel={`${unitLabel(unit.name)}, read-only`}
            />
          </Suspense>
        )}
      </div>
    </div>
  );
}
