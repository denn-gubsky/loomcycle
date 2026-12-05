import { useCallback, useEffect, useMemo, useState } from "react";
import { FlaskConical, Plus } from "lucide-react";
import { getAclDef, listAclDefs, putAclDef, retireAclDef, validateAclRules, type AclDefRow, type AclList } from "../../api";
import {
  emptyRuleDraft,
  listNameError,
  rulesFromSlots,
  rulesFromText,
  rulesToText,
  slotsFromRules,
  validateDraft,
  draftDocFor,
  type AclCatalog,
  type Slot,
} from "../../lib/aclRules";
import ErrorNotice from "../ErrorNotice";
import Splitter from "../Splitter";
import { CollapseButton, DetailHeader, PaneRail, TreeItem, treeKeyDown, usePersistedFlag, type Crumb } from "../console/parts";
import { RuleEditor } from "./RuleEditor";
import { ConfigPill } from "./BindingsTab";
import { useAccessT, type AccessT } from "../../i18n/access";

// PoliciesTab — ACL rule lists (/access/policies), as the two-pane console of the
// other pages: the tenant's stored lists, the lists the config declares and the
// built-in baselines (code constants) as sections on the left; the selected list
// on the right in an editor whose rules are authored either in the structured
// editor (catalog-driven pickers) or in the JSON/YAML view, with Validate,
// Simulate unsaved, Save and Retire in its header. Save validates with
// op=validate first, then op=create. Config and built-in lists open read-only.

export interface Editing {
  name: string;
  description: string;
  isNew: boolean;
  builtin: boolean;
  // Declared in the config: no stored row to save or retire.
  config?: boolean;
  retired: boolean;
  version?: number;
  slots: Slot[];
}

export type PolicySection = "stored" | "config" | "builtin";

export const POLICY_SECTIONS: { id: PolicySection; label: string; about: string }[] = [
  { id: "stored", label: "rule lists", about: "This tenant's own rule lists: edit, save a new version, or retire." },
  { id: "config", label: "from config", about: "Declared in the server's config (acls:); change them there. Read-only here." },
  {
    id: "builtin",
    label: "built-in",
    about: "Code constants: the baseline list for each token class. Read-only; open one to read it or to start a list from it.",
  },
];

// The sections' words in the page's language; POLICY_SECTIONS keeps the English.
export function policySectionText(t: AccessT, id: PolicySection): { label: string; about: string } {
  switch (id) {
    case "stored":
      return { label: t("access.acl.policies.section.stored"), about: t("access.acl.policies.section.stored.about") };
    case "config":
      return { label: t("access.acl.policies.section.config"), about: t("access.acl.policies.section.config.about") };
    case "builtin":
      return { label: t("access.acl.policies.section.builtin"), about: t("access.acl.policies.section.builtin.about") };
  }
}

function sectionLabel(t: AccessT, e: Editing): string {
  return policySectionText(t, e.builtin ? "builtin" : e.config ? "config" : "stored").label;
}

// policyRows sorts the lists into their sections, the filter applied, each
// section by name; a stored list keeps its retired flag for the row's mark.
export function policyRows(
  rows: AclDefRow[],
  builtin: AclList[],
  q: string,
): Record<PolicySection, { name: string; rules: number; description?: string; retired?: boolean; version?: number }[]> {
  const t = q.trim().toLowerCase();
  const keep = (name: string, description?: string) =>
    t === "" || name.toLowerCase().includes(t) || (description ?? "").toLowerCase().includes(t);
  const out: Record<PolicySection, { name: string; rules: number; description?: string; retired?: boolean; version?: number }[]> = {
    stored: [],
    config: [],
    builtin: [],
  };
  for (const r of rows) {
    if (!keep(r.name, r.description)) continue;
    out[r.source === "config" ? "config" : "stored"].push({
      name: r.name,
      rules: (r.rules ?? []).length,
      description: r.description,
      retired: !!r.retired_at,
      version: r.version,
    });
  }
  for (const b of builtin) if (keep(b.name, b.description)) out.builtin.push({ name: b.name, rules: (b.rules ?? []).length, description: b.description });
  out.stored.sort((a, b) => a.name.localeCompare(b.name));
  out.config.sort((a, b) => a.name.localeCompare(b.name));
  return out;
}

export default function PoliciesTab({
  tenant,
  catalog,
  onSimulate,
  title,
}: {
  tenant?: string;
  catalog: AclCatalog | null;
  onSimulate: (draftYaml: string) => void;
  // The page's title line (the tenant and the mode), drawn above the panes.
  title?: React.ReactNode;
}) {
  const t = useAccessT();
  const [rows, setRows] = useState<AclDefRow[] | null>(null);
  const [builtin, setBuiltin] = useState<AclList[]>([]);
  const [includeRetired, setIncludeRetired] = useState(false);
  const [err, setErr] = useState<unknown>(null);
  const [editing, setEditing] = useState<Editing | null>(null);
  const [filter, setFilter] = useState("");
  const [closed, setClosed] = useState<ReadonlySet<PolicySection>>(new Set());
  const [treeHidden, setTreeHidden] = usePersistedFlag("loomcycle.policies.collapsed.tree");
  const [sectionShown, setSectionShown] = useState<PolicySection | null>(null);
  // Bumped each time a list is opened or started, and NOT on save: the editor
  // keeps its state (and its "saved" note) across a save that bumps the version.
  const [openSeq, setOpenSeq] = useState(0);
  const startEditing = (e: Editing) => {
    setOpenSeq((n) => n + 1);
    setSectionShown(null);
    setEditing(e);
  };

  const refresh = useCallback(async () => {
    setErr(null);
    try {
      const r = await listAclDefs(includeRetired, tenant);
      setRows(r.acls ?? []);
      setBuiltin(r.builtin ?? []);
    } catch (e) {
      setErr(e);
      setRows([]);
    }
  }, [includeRetired, tenant]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const open = async (name: string) => {
    if (!catalog) return;
    setErr(null);
    try {
      const row = await getAclDef(name, tenant);
      startEditing({
        name: row.name,
        description: row.description ?? "",
        isNew: false,
        builtin: false,
        config: row.source === "config",
        retired: !!row.retired_at,
        version: row.version,
        slots: slotsFromRules(catalog, row.rules ?? [], t),
      });
    } catch (e) {
      setErr(e);
    }
  };
  const openBuiltin = (name: string) => {
    const b = builtin.find((x) => x.name === name);
    if (b && catalog)
      startEditing({
        name: b.name,
        description: b.description ?? "",
        isNew: false,
        builtin: true,
        retired: false,
        slots: slotsFromRules(catalog, b.rules ?? [], t),
      });
  };
  const startNew = () =>
    catalog &&
    startEditing({ name: "", description: "", isNew: true, builtin: false, retired: false, slots: [{ kind: "draft", draft: emptyRuleDraft(catalog) }] });

  const sections = useMemo(() => policyRows(rows ?? [], builtin, filter), [rows, builtin, filter]);
  const filtering = filter.trim() !== "";
  const toggle = (id: PolicySection) =>
    setClosed((cur) => {
      const n = new Set(cur);
      if (n.has(id)) n.delete(id);
      else n.add(id);
      return n;
    });
  const selectedKey = editing && !editing.isNew ? `${editing.builtin ? "builtin" : editing.config ? "config" : "stored"}:${editing.name}` : "";

  const tree = (
    <div className="console-pane">
      <div className="console-toolbar">
        <label className="acl-check" title={t("access.acl.policies.retiredTitle")}>
          <input type="checkbox" checked={includeRetired} onChange={(e) => setIncludeRetired(e.target.checked)} />{" "}
          {t("access.acl.policies.retired")}
        </label>
        <div className="console-toolbar-actions">
          <button type="button" className="console-btn console-icon-btn" onClick={() => void refresh()}
            title={t("access.acl.policies.reload")}
            aria-label={t("access.acl.policies.reload")}
          >
            ↻
          </button>
          <button
            type="button"
            className="console-btn console-primary"
            onClick={startNew}
            disabled={!catalog}
            title={t("access.acl.policies.newTitle")}
          >
            {t("access.acl.common.new")}
          </button>
          <CollapseButton label={t("access.acl.policies.pane")} onClick={() => setTreeHidden(true)} />
        </div>
      </div>
      <div className="console-find" role="search">
        <input
          type="search"
          placeholder={t("access.acl.common.filterNameDesc")}
          aria-label={t("access.acl.policies.filterAria")}
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      <div className="console-tree-box">
        <PolicyTree
          sections={sections}
          loading={rows === null}
          filtering={filtering}
          closed={closed}
          onToggle={toggle}
          selectedKey={selectedKey}
          selectedSection={sectionShown}
          onSelectSection={(id) => {
            setEditing(null);
            setSectionShown(id);
          }}
          onOpen={(section, name) => (section === "builtin" ? openBuiltin(name) : void open(name))}
        />
      </div>
    </div>
  );

  let detail;
  if (editing && catalog) {
    detail = (
      <PolicyEditor
        key={openSeq}
        catalog={catalog}
        initial={editing}
        tenant={tenant}
        onClose={() => {
          setSectionShown(editing.isNew ? null : editing.builtin ? "builtin" : editing.config ? "config" : "stored");
          setEditing(null);
        }}
        onSaved={(row) => {
          setEditing({
            ...editing,
            name: row.name,
            isNew: false,
            retired: false,
            version: row.version,
            slots: slotsFromRules(catalog, row.rules ?? [], t),
          });
          void refresh();
        }}
        onRetired={() => {
          setEditing(null);
          setSectionShown("stored");
          void refresh();
        }}
        onSimulate={onSimulate}
      />
    );
  } else {
    const sec = sectionShown ? policySectionText(t, sectionShown) : undefined;
    const pageTitle = t("access.acl.policies.title");
    detail = (
      <div className="console-detail">
        <DetailHeader
          crumbs={sec ? [{ label: pageTitle, onClick: () => setSectionShown(null) }, { label: sec.label }] : [{ label: pageTitle }]}
          actions={
            <button type="button" className="console-primary" onClick={startNew} disabled={!catalog}>
              {t("access.acl.policies.newList")}
            </button>
          }
        />
        <div className="console-detail-body">
          {sec && <p className="settings-help">{sec.about}</p>}
          <p className="settings-help">{t("access.acl.policies.help")}</p>
          {rows !== null && rows.length === 0 && <p className="settings-help">{t("access.acl.policies.emptyHelp")}</p>}
        </div>
      </div>
    );
  }

  return (
    <div className="console-page">
      <div className="console-title">
        <h2>{t("access.acl.policies.title")}</h2>
        {title}
      </div>
      <ErrorNotice error={err} />
      <Splitter
        className="console-split"
        defaultLeftWidth={300}
        minLeftWidth={220}
        minRightWidth={480}
        storageKey="loomcycle.split.policies"
        hideLeft={treeHidden}
        onHandleDoubleClick={() => setTreeHidden(true)}
        leftRail={<PaneRail label={t("access.acl.policies.pane")} onExpand={() => setTreeHidden(false)} />}
      >
        {tree}
        <div className="console-pane">{detail}</div>
      </Splitter>
    </div>
  );
}

// PolicyTree is the left pane's list: the sections and, under each, its lists on
// one line — the name, a retired mark, the rule count.
export function PolicyTree({
  sections,
  loading,
  filtering,
  closed,
  onToggle,
  selectedKey,
  selectedSection,
  onSelectSection,
  onOpen,
}: {
  sections: ReturnType<typeof policyRows>;
  loading: boolean;
  filtering: boolean;
  closed: ReadonlySet<PolicySection>;
  onToggle: (id: PolicySection) => void;
  selectedKey: string;
  selectedSection: PolicySection | null;
  onSelectSection: (id: PolicySection) => void;
  onOpen: (section: PolicySection, name: string) => void;
}) {
  const t = useAccessT();
  if (loading) return <p className="console-tree-note">{t("access.acl.common.loading")}</p>;
  return (
    <>
      <ul className="etree" role="tree" aria-label={t("access.acl.policies.treeAria")} onKeyDown={treeKeyDown}>
        {POLICY_SECTIONS.map((sec) => {
          const rows = sections[sec.id];
          const text = policySectionText(t, sec.id);
          // The tenant's own section is always shown: an empty one says what to do.
          if (rows.length === 0 && (sec.id !== "stored" || filtering)) return null;
          return (
            <TreeItem
              key={sec.id}
              depth={0}
              className="onto-section"
              expandable={rows.length > 0}
              expanded={filtering || !closed.has(sec.id)}
              onToggle={() => onToggle(sec.id)}
              selected={selectedSection === sec.id}
              onSelect={() => onSelectSection(sec.id)}
              tabbable={selectedSection === sec.id || (!selectedKey && !selectedSection && sec.id === "stored")}
              name={text.label}
              title={text.about}
              count={
                <span className="etree-count" aria-label={t("access.acl.policies.countLists", { count: rows.length })}>
                  {rows.length}
                </span>
              }
            >
              {rows.map((r) => {
                const key = `${sec.id}:${r.name}`;
                return (
                  <TreeItem
                    key={key}
                    depth={1}
                    expandable={false}
                    expanded={false}
                    onToggle={() => {}}
                    selected={selectedKey === key}
                    onSelect={() => onOpen(sec.id, r.name)}
                    tabbable={selectedKey === key}
                    name={r.name}
                    title={[r.name, r.description, t("access.acl.policies.ruleCount", { count: r.rules })].filter(Boolean).join(" — ")}
                    marks={
                      r.retired ? (
                        <span className="etree-marks">
                          <span className="console-mark console-mark-warn">{t("access.acl.state.retired")}</span>
                        </span>
                      ) : undefined
                    }
                    count={
                      <span className="etree-count" aria-label={t("access.acl.policies.countRules", { count: r.rules })}>
                        {r.rules}
                      </span>
                    }
                  />
                );
              })}
            </TreeItem>
          );
        })}
      </ul>
      {sections.stored.length === 0 && !filtering && (
        <p className="console-tree-note">{t("access.acl.policies.emptyNote")}</p>
      )}
    </>
  );
}

export function PolicyEditor({
  catalog,
  initial,
  tenant,
  onClose,
  onSaved,
  onRetired,
  onSimulate,
}: {
  catalog: AclCatalog;
  initial: Editing;
  tenant?: string;
  onClose: () => void;
  onSaved: (row: AclDefRow) => void;
  onRetired: () => void;
  onSimulate: (draftYaml: string) => void;
}) {
  const t = useAccessT();
  const [name, setName] = useState(initial.name);
  const [description, setDescription] = useState(initial.description);
  const [slots, setSlots] = useState<Slot[]>(initial.slots);
  const [format, setFormat] = useState<"yaml" | "json">("yaml");
  // null = the text view mirrors the structured rules; a string = the
  // operator is editing the text, not yet applied.
  const [text, setText] = useState<string | null>(null);
  const [textErr, setTextErr] = useState("");
  const [status, setStatus] = useState<{ ok: boolean; msg: string } | null>(null);
  const [err, setErr] = useState<unknown>(null);
  const [busy, setBusy] = useState(false);
  const readOnly = initial.builtin || !!initial.config;

  const rules = rulesFromSlots(catalog, slots);
  const shownText = text ?? rulesToText(rules, format);
  const draftErrors = slots.some((s) => s.kind === "draft" && validateDraft(catalog, s.draft, t).length > 0);
  const nameErr = initial.isNew ? listNameError(name, t) : null;

  const setSlot = (i: number, s: Slot) => setSlots(slots.map((x, j) => (j === i ? s : x)));
  const move = (i: number, delta: -1 | 1) => {
    const next = [...slots];
    const [s] = next.splice(i, 1);
    next.splice(i + delta, 0, s);
    setSlots(next);
  };

  const applyText = () => {
    const res = rulesFromText(shownText, t);
    if (!res.ok) {
      setTextErr(res.error);
      return;
    }
    setSlots(slotsFromRules(catalog, res.rules, t));
    setText(null);
    setTextErr("");
  };

  const validate = async (): Promise<boolean> => {
    setErr(null);
    setStatus(null);
    try {
      const r = await validateAclRules(rules, tenant);
      setStatus({ ok: true, msg: t("access.acl.policies.valid", { count: r.rules, version: String(r.catalog_version) }) });
      return true;
    } catch (e) {
      setErr(e);
      return false;
    }
  };

  const save = async () => {
    if (busy || nameErr || draftErrors || text !== null) return;
    setBusy(true);
    try {
      if (!(await validate())) return;
      const row = await putAclDef({ name: name.trim(), description: description.trim() || undefined, rules }, tenant);
      setStatus({ ok: true, msg: t("access.acl.policies.saved", { name: row.name, version: String(row.version) }) });
      onSaved(row);
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };

  const retire = async () => {
    if (!confirm(t("access.acl.policies.confirmRetire", { name: initial.name }))) return;
    setBusy(true);
    try {
      await retireAclDef(initial.name, tenant);
      onRetired();
    } catch (e) {
      setErr(e);
    } finally {
      setBusy(false);
    }
  };

  const crumbs: Crumb[] = [
    { label: initial.isNew ? t("access.acl.policies.title") : sectionLabel(t, initial), onClick: onClose },
    { label: initial.isNew ? t("access.acl.policies.newCrumb") : initial.name },
  ];
  const simulate = () =>
    onSimulate(draftDocFor({ name: name.trim() || "draft", ...(description.trim() ? { description: description.trim() } : {}), rules }));

  return (
    <div className="console-detail">
      <DetailHeader
        crumbs={crumbs}
        actions={
          <>
            <button type="button" onClick={() => void validate()} disabled={busy || text !== null}>
              {t("access.acl.policies.validate")}
            </button>
            <button type="button" title={t("access.acl.policies.simulateTitle")} onClick={simulate} disabled={text !== null}>
              <FlaskConical size={14} /> {t("access.acl.policies.simulate")}
            </button>
            {!readOnly && (
              <button
                type="button"
                className="console-primary"
                onClick={() => void save()}
                disabled={busy || !!nameErr || draftErrors || text !== null}
                title={text !== null ? t("access.acl.policies.applyFirst") : draftErrors ? t("access.acl.policies.fixFirst") : undefined}
              >
                {busy ? t("access.acl.policies.saving") : t("access.acl.policies.save")}
              </button>
            )}
            {!readOnly && !initial.isNew && !initial.retired && (
              <button type="button" className="danger" onClick={() => void retire()} disabled={busy}>
                {t("access.acl.policies.retire")}
              </button>
            )}
          </>
        }
      />
      <div className="console-detail-body">
      <div className="acl-editor-marks">
        {initial.version ? <span className="console-mark">{`v${initial.version}`}</span> : null}
        {initial.builtin && <span className="status-pill acl-pill-builtin">{t("access.acl.policies.builtinPill")}</span>}
        {initial.config && <ConfigPill what="list" />}
        {initial.retired && <span className="status-pill status-retired">{t("access.acl.policies.retiredPill")}</span>}
        {status && <span className={status.ok ? "settings-flash" : "settings-error"}>{status.msg}</span>}
      </div>
      <div className="acl-form-row">
        <input
          type="text"
          aria-label={t("access.acl.policies.listName")}
          placeholder={t("access.acl.policies.listNamePlaceholder")}
          value={name}
          disabled={!initial.isNew}
          onChange={(e) => setName(e.target.value)}
        />
        <input
          type="text"
          aria-label={t("access.acl.policies.listDescription")}
          placeholder={t("access.acl.common.descOptional")}
          value={description}
          disabled={readOnly}
          onChange={(e) => setDescription(e.target.value)}
        />
      </div>
      {nameErr && name !== "" && <div className="settings-error">{nameErr}</div>}
      <p className="settings-help">
        {/* The effects as they are written in a rule: identifiers, not words. */}
        {t.rich("access.acl.policies.rulesHelp", {
          deny: <code>{"deny"}</code>,
          allow: <code>{"allow"}</code>,
          ruleN: <em>{t("access.acl.policies.ruleN")}</em>,
        })}
      </p>

      {slots.map((s, i) =>
        s.kind === "draft" ? (
          <RuleEditor
            key={i}
            catalog={catalog}
            draft={s.draft}
            index={i}
            count={slots.length}
            readOnly={readOnly}
            onChange={(d) => setSlot(i, { kind: "draft", draft: d })}
            onRemove={slots.length > 1 ? () => setSlots(slots.filter((_, j) => j !== i)) : undefined}
            onMove={(delta) => move(i, delta)}
          />
        ) : (
          <div className="acl-rule acl-rule-raw" key={i}>
            <div className="acl-rule-head">
              <span className="acl-rule-index">{t("access.acl.rule.index", { index: String(i) })}</span>
              <span className="settings-muted">{s.why}</span>
            </div>
            <pre className="acl-raw">{JSON.stringify(s.rule, null, 2)}</pre>
          </div>
        ),
      )}
      {!readOnly && (
        <button type="button" className="console-btn" onClick={() => setSlots([...slots, { kind: "draft", draft: emptyRuleDraft(catalog) }])}>
          <Plus size={14} /> {t("access.acl.policies.addRule")}
        </button>
      )}

      <details className="acl-text-view" open={text !== null}>
        <summary>{t("access.acl.policies.textView")}</summary>
        <div className="acl-text-tools">
          <select aria-label={t("access.acl.policies.format")} value={format} onChange={(e) => setFormat(e.target.value as "yaml" | "json")} disabled={text !== null}>
            {/* Format names, kept in English (the glossary's "Keep in English"). */}
            <option value="yaml">{"YAML"}</option>
            <option value="json">{"JSON"}</option>
          </select>
          {text !== null && (
            <>
              <button type="button" className="console-btn console-primary" onClick={applyText}>
                {t("access.acl.policies.applyText")}
              </button>
              <button
                type="button"
                className="console-btn"
                onClick={() => {
                  setText(null);
                  setTextErr("");
                }}
              >
                {t("access.acl.policies.discardText")}
              </button>
            </>
          )}
        </div>
        {/* The rules as YAML or JSON: identifiers, not prose. */}
        <textarea
          data-i18n-ignore
          className="acl-text"
          aria-label={t("access.acl.policies.rulesAsText")}
          spellCheck={false}
          rows={Math.min(30, Math.max(8, shownText.split("\n").length + 1))}
          value={shownText}
          readOnly={readOnly}
          onChange={(e) => setText(e.target.value)}
        />
        {textErr && <div className="settings-error">{textErr}</div>}
      </details>

      <ErrorNotice error={err} />
      </div>
    </div>
  );
}
