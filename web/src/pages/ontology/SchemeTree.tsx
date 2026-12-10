import { useCallback, useEffect, useRef, useState, type DragEvent, type ReactNode } from "react";
import { useFormat } from "@loomcycle/i18n";
import {
  addOntologyConcept,
  getOntologySchemeTree,
  mergeOntologyConcept,
  moveOntologyEntry,
  ontologyPlacements,
  ontologySplitGroups,
  planOntologyChanges,
  planOntologyRetire,
  renameOntologyEntry,
  retireOntologyEntry,
  schemeTopChunk,
  type OntologyConcept,
  type OntologyScheme,
  type OntologySchemeTreeDocument,
  type OntologySchemeTreeNode,
  type OntologySchemeTreeScheme,
} from "../../api";
import { useKnowledgeT } from "../../i18n/knowledge";
import { applyWithPlan, retireWithPlan, type PlanSteps } from "../../lib/ontologyRetirePlan";
import {
  conceptTargets,
  fixedReason,
  outcomeCounts,
  splitChanges,
  treeConfirmText,
  type TreeGesture,
} from "../../lib/ontologyTreeEdit";
import { TreeItem, treeKeyDown } from "../../components/console/parts";
import { markLabel } from "./entries";

// SchemeTree is a scheme's Tree tab (RFC HU P3): its concepts as the P1 document tree,
// read one level at a time, and — for an operator — the editing gestures. Rename,
// move, merge and retire are each planned first; the operator confirms against the
// plan's risk and counts, and the change is applied with the plan's fingerprint
// (applyWithPlan, which plans again once on plan_stale). Adding a concept needs no
// plan: nothing rests on a new entry. A split (ruling Q4) is composed here: the new
// concepts are added, then one placements call moves the chosen documents.
//
// Every drag has a keyboard path (ruling Q3): "Move to…" and "Merge into…" open a
// picker, so nothing needs a pointer. Drag and drop is native HTML5: a concept dropped
// on another moves under it, with Alt held it merges into it, and dropped on the
// scheme's own row it moves to the top.

const TOP = "";
const TOP_TARGET = "__top__";

type Level = { children: OntologySchemeTreeNode[]; documents: OntologySchemeTreeDocument[]; next?: string };
type Panel = "rename" | "move" | "merge" | "add" | "split" | null;

const keyOf = (n: OntologySchemeTreeNode) => n.chunk_id ?? n.tag;

export default function SchemeTree({
  scheme,
  decides,
  withQuestions,
  onChanged,
}: {
  // The scheme as the ontology read gives it: its chunk, @document, @locked and the
  // concepts the pickers offer.
  scheme: OntologyScheme;
  // The caller may change the ontology (an operator); a member reads the tree only.
  decides: boolean;
  // The ontology declares competency questions, so a plan runs them.
  withQuestions: boolean;
  // Re-read the ontology after a change, so the rest of the page shows it.
  onChanged: () => Promise<void> | void;
}) {
  const t = useKnowledgeT();
  const fmt = useFormat();
  const [root, setRoot] = useState<OntologySchemeTreeScheme | null>(null);
  const [levels, setLevels] = useState<Map<string, Level>>(() => new Map());
  const [open, setOpen] = useState<Set<string>>(() => new Set());
  const [selected, setSelected] = useState<OntologySchemeTreeNode | null>(null);
  const [panel, setPanel] = useState<Panel>(null);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [note, setNote] = useState<string | null>(null);
  const dragged = useRef<OntologySchemeTreeNode | null>(null);
  const openRef = useRef(open);
  openRef.current = open;

  const readLevel = useCallback(
    async (key: string): Promise<Level | null> => {
      try {
        const r = await getOntologySchemeTree(scheme.name, { node: key || undefined, includeProposed: true });
        if (key === TOP) setRoot(r.scheme);
        return { children: r.children ?? [], documents: r.documents ?? [], next: r.next_cursor };
      } catch (e) {
        // A level gone since (a concept merged or moved away) is dropped, not shown as
        // an error; the top failing is.
        if (key === TOP) setErr(e instanceof Error ? e.message : String(e));
        return null;
      }
    },
    [scheme.name],
  );

  // reload reads the top and every open level again: after a change the counts and
  // places of many nodes move, so nothing is patched in place.
  const reload = useCallback(
    async (extra?: string) => {
      const keys = [TOP, ...openRef.current];
      if (extra !== undefined && !keys.includes(extra)) keys.push(extra);
      const next = new Map<string, Level>();
      for (const k of keys) {
        const lv = await readLevel(k);
        if (lv) next.set(k, lv);
      }
      setLevels(next);
    },
    [readLevel],
  );

  useEffect(() => {
    setLevels(new Map());
    setOpen(new Set());
    setSelected(null);
    setPanel(null);
    setNote(null);
    setErr(null);
    void reload();
    // The scheme is the view: another scheme starts it again (reload follows
    // scheme.name through readLevel).
  }, [reload]);

  const toggle = async (n: OntologySchemeTreeNode) => {
    const k = keyOf(n);
    const nextOpen = new Set(open);
    if (!nextOpen.delete(k)) nextOpen.add(k);
    setOpen(nextOpen);
    if (nextOpen.has(k) && !levels.has(k)) {
      const lv = await readLevel(k);
      if (lv) setLevels((m) => new Map(m).set(k, lv));
    }
  };

  const select = async (n: OntologySchemeTreeNode | null) => {
    setSelected(n);
    setPanel(null);
    const k = n ? keyOf(n) : TOP;
    if (!levels.has(k)) {
      const lv = await readLevel(k);
      if (lv) setLevels((m) => new Map(m).set(k, lv));
    }
  };

  const conceptOf = (n: OntologySchemeTreeNode): OntologyConcept | undefined =>
    (scheme.concepts ?? []).find((c) => (n.chunk_id && c.chunk_id === n.chunk_id) || c.tag === n.tag);
  const fixed = (n: OntologySchemeTreeNode) => fixedReason(scheme, root?.origin, { tag: n.tag, retired: n.retired });
  const editable = (n: OntologySchemeTreeNode) => decides && !!n.chunk_id && !fixed(n);

  // run applies one gesture. It answers the note to show, or null when the operator
  // declined; either way a change re-reads the ontology and the tree.
  const run = async (gesture: () => Promise<string | null>) => {
    if (busy) return;
    setBusy(true);
    setErr(null);
    setNote(null);
    try {
      const done = await gesture();
      if (done !== null) {
        setNote(done);
        setPanel(null);
        await onChanged();
        await reload(selected ? keyOf(selected) : undefined);
      }
    } catch (e) {
      setErr(t("knowledge.ontology.schemeTree.refused", { reason: e instanceof Error ? e.message : String(e) }));
    } finally {
      setBusy(false);
    }
  };

  const planned = <T,>(gesture: TreeGesture, name: string, to: string, steps: PlanSteps<T>) =>
    applyWithPlan<T>((plan) => treeConfirmText(gesture, name, to, plan, t), steps);
  const ask = (text: string) => window.confirm(text);

  const rename = (n: OntologySchemeTreeNode, name: string) =>
    run(async () => {
      const id = n.chunk_id!;
      const done = await planned("rename", n.name, name, {
        plan: () => planOntologyChanges([{ op: "rename", entry: id, name }], withQuestions),
        apply: (fp) => renameOntologyEntry(id, name, fp).then(() => true),
        confirm: ask,
      });
      return done ? t("knowledge.ontology.schemeTree.done.rename", { name }) : null;
    });

  const move = (n: OntologySchemeTreeNode, target: string, label: string) =>
    run(async () => {
      const id = n.chunk_id!;
      const parent = target === TOP_TARGET ? await schemeTopChunk(scheme) : target;
      const done = await planned("move", n.name, label, {
        plan: () => planOntologyChanges([{ op: "move", entry: id, parent }], withQuestions),
        apply: (fp) => moveOntologyEntry(id, parent, fp).then(() => true),
        confirm: ask,
      });
      return done ? t("knowledge.ontology.schemeTree.done.move", { name: n.name, to: label }) : null;
    });

  const merge = (n: OntologySchemeTreeNode, into: string, label: string) =>
    run(async () => {
      const id = n.chunk_id!;
      const done = await planned("merge", n.name, label, {
        plan: () => planOntologyChanges([{ op: "merge", entry: id, into }], withQuestions),
        apply: (fp) => mergeOntologyConcept(id, into, fp).then(() => true),
        confirm: ask,
      });
      if (done && selected && keyOf(selected) === keyOf(n)) setSelected(null);
      return done ? t("knowledge.ontology.schemeTree.done.merge", { name: n.name, to: label }) : null;
    });

  const retire = (n: OntologySchemeTreeNode) =>
    run(async () => {
      const id = n.chunk_id!;
      const done = await retireWithPlan(
        n.name,
        { plan: () => planOntologyRetire(id, withQuestions), retire: (fp) => retireOntologyEntry(id, fp), confirm: ask },
        t,
      );
      return done ? t("knowledge.ontology.schemeTree.done.retire", { name: n.name }) : null;
    });

  const add = (under: OntologySchemeTreeNode | null, name: string) =>
    run(async () => {
      const parent = under?.chunk_id ?? (await schemeTopChunk(scheme));
      await addOntologyConcept(parent, name);
      if (under) setOpen((s) => new Set(s).add(keyOf(under)));
      return t("knowledge.ontology.schemeTree.done.add", { name });
    });

  // split adds the new concepts under n, then moves the chosen documents to them in one
  // placements call. Not atomic (ruling Q4): what was added stays, and the note says how
  // far it got.
  const split = (n: OntologySchemeTreeNode, names: string[], assigned: Map<string, number>) =>
    run(async () => {
      const moved = [...assigned.values()].filter((i) => i < names.length).length;
      if (!ask(t("knowledge.ontology.schemeTree.split.confirm", { name: n.name, names: names.join(", "), moved }))) return null;
      const ids: string[] = [];
      for (const name of names) {
        try {
          ids.push(await addOntologyConcept(n.chunk_id!, name));
        } catch (e) {
          return t("knowledge.ontology.schemeTree.split.addFailed", {
            names: names.slice(0, ids.length).join(", ") || "—",
            reason: e instanceof Error ? e.message : String(e),
          });
        }
      }
      setOpen((s) => new Set(s).add(keyOf(n)));
      const changes = splitChanges(n.chunk_id!, assigned, ids);
      if (changes.length === 0) return t("knowledge.ontology.schemeTree.split.doneNoMoves", { names: names.join(", ") });
      try {
        const res = await ontologyPlacements(scheme.name, changes);
        return t("knowledge.ontology.schemeTree.split.done", { names: names.join(", "), outcomes: outcomeCounts(res.counts) });
      } catch (e) {
        return t("knowledge.ontology.schemeTree.split.partial", {
          names: names.join(", "),
          reason: e instanceof Error ? e.message : String(e),
        });
      }
    });

  // Native drag and drop. The dragged node is kept here rather than read back from the
  // dataTransfer, which a browser hides until the drop.
  const dragProps = (target: OntologySchemeTreeNode | null) => {
    const src = target && editable(target);
    // A concept is taken by the scheme's row unless it is already at the top, and by a
    // concept outside its own subtree.
    const canTake = (d: OntologySchemeTreeNode | null) =>
      !!d &&
      decides &&
      (target === null
        ? !(levels.get(TOP)?.children ?? []).some((c) => keyOf(c) === keyOf(d))
        : !!target.chunk_id && !target.retired && target.tag !== d.tag && !target.tag.startsWith(d.tag + "/"));
    return {
      draggable: !!src,
      onDragStart: src
        ? (e: DragEvent<HTMLDivElement>) => {
            dragged.current = target;
            e.dataTransfer?.setData("text/plain", target.tag);
            if (e.dataTransfer) e.dataTransfer.effectAllowed = "move";
          }
        : undefined,
      onDragEnd: () => {
        dragged.current = null;
      },
      onDragOver: (e: DragEvent<HTMLDivElement>) => {
        if (!canTake(dragged.current)) return;
        e.preventDefault();
        if (e.dataTransfer) e.dataTransfer.dropEffect = "move";
      },
      onDrop: (e: DragEvent<HTMLDivElement>) => {
        const d = dragged.current;
        dragged.current = null;
        if (!d || !canTake(d)) return;
        e.preventDefault();
        if (target === null) void move(d, TOP_TARGET, t("knowledge.ontology.schemeTree.move.top"));
        else if (e.altKey) void merge(d, target.chunk_id!, target.name);
        else void move(d, target.chunk_id!, target.name);
      },
    };
  };

  const renderNodes = (nodes: OntologySchemeTreeNode[], depth: number): ReactNode =>
    nodes.map((n) => {
      const k = keyOf(n);
      const isOpen = open.has(k);
      const lv = levels.get(k);
      return (
        <TreeItem
          key={k}
          depth={depth}
          expandable={!!n.has_children}
          expanded={isOpen}
          onToggle={() => void toggle(n)}
          selected={!!selected && keyOf(selected) === k}
          onSelect={() => void select(n)}
          tabbable={!!selected && keyOf(selected) === k}
          name={n.name}
          title={n.tag}
          rowProps={dragProps(n)}
          marks={
            n.retired ? (
              <span className="etree-marks">
                <span className="console-mark console-mark-warn">{markLabel("retired", t)}</span>
              </span>
            ) : undefined
          }
          count={
            <span className="etree-count" aria-label={t("knowledge.ontology.schemeTree.members", { count: n.members })}>
              {fmt.number(n.members)}
            </span>
          }
        >
          {isOpen && lv ? renderNodes(lv.children, depth + 1) : undefined}
        </TreeItem>
      );
    });

  const top = levels.get(TOP);
  const sel = selected;
  const selLevel = levels.get(sel ? keyOf(sel) : TOP);
  const why = sel ? fixed(sel) : null;
  const whyText = why ? t(`knowledge.ontology.schemeTree.fixed.${why}`) : undefined;
  const canEdit = !!sel && editable(sel);
  // A narrower concept may still be added under an adopted scheme's concepts (RFC HU §4).
  const canAdd = decides && !scheme.locked && (sel ? !!sel.chunk_id && !sel.retired : true);

  return (
    <div className="onto-scheme-tree">
      {root && (
        <p className="settings-help">
          {t("knowledge.ontology.schemeTree.totals", { members: fmt.number(root.members), unplaced: fmt.number(root.unplaced) })}
        </p>
      )}
      {decides && <p className="settings-help">{t("knowledge.ontology.schemeTree.dragHint")}</p>}
      {err && <div className="settings-error">{err}</div>}
      {note && (
        <div className="settings-help" role="status">
          {note}
        </div>
      )}
      <ul
        className="etree"
        role="tree"
        aria-label={t("knowledge.ontology.schemeTree.aria", { name: scheme.name })}
        onKeyDown={treeKeyDown}
      >
        <TreeItem
          depth={0}
          expandable={true}
          expanded={true}
          onToggle={() => undefined}
          selected={!sel}
          onSelect={() => void select(null)}
          tabbable={!sel}
          name={scheme.name}
          rowProps={dragProps(null)}
        >
          {top ? (
            renderNodes(top.children, 1)
          ) : (
            <li role="none" className="console-tree-note">
              {t("knowledge.ontology.schemeTree.loading")}
            </li>
          )}
        </TreeItem>
      </ul>

      {decides && (
        <div className="onto-tree-actions" role="group" aria-label={t("knowledge.ontology.schemeTree.actionsAria", { name: sel?.name ?? scheme.name })}>
          {sel && (
            <>
              <button type="button" disabled={busy || !canEdit} title={whyText} onClick={() => setPanel("rename")}>
                {t("knowledge.ontology.schemeTree.action.rename")}
              </button>
              <button type="button" disabled={busy || !canEdit} title={whyText} onClick={() => setPanel("move")}>
                {t("knowledge.ontology.schemeTree.action.move")}
              </button>
              <button type="button" disabled={busy || !canEdit} title={whyText} onClick={() => setPanel("merge")}>
                {t("knowledge.ontology.schemeTree.action.merge")}
              </button>
              <button type="button" disabled={busy || !canEdit} title={whyText} onClick={() => setPanel("split")}>
                {t("knowledge.ontology.schemeTree.action.split")}
              </button>
            </>
          )}
          <button type="button" disabled={busy || !canAdd} onClick={() => setPanel("add")}>
            {t("knowledge.ontology.schemeTree.action.add")}
          </button>
          {sel && (
            <button type="button" disabled={busy || !canEdit} title={whyText} onClick={() => void retire(sel)}>
              {t("knowledge.ontology.schemeTree.action.retire")}
            </button>
          )}
        </div>
      )}
      {decides && whyText && <p className="settings-help">{whyText}</p>}

      {decides && sel && panel === "rename" && (
        <NameForm
          key={`rename-${keyOf(sel)}`}
          label={t("knowledge.ontology.schemeTree.rename.label")}
          initial={sel.name}
          submit={t("knowledge.ontology.schemeTree.rename.submit")}
          busy={busy}
          onSubmit={(name) => void rename(sel, name)}
          onCancel={() => setPanel(null)}
        />
      )}
      {decides && panel === "add" && (
        <NameForm
          key={`add-${sel ? keyOf(sel) : TOP}`}
          label={
            sel
              ? t("knowledge.ontology.schemeTree.add.under", { name: sel.name })
              : t("knowledge.ontology.schemeTree.add.top", { name: scheme.name })
          }
          initial=""
          submit={t("knowledge.ontology.schemeTree.add.submit")}
          busy={busy}
          onSubmit={(name) => void add(sel, name)}
          onCancel={() => setPanel(null)}
        />
      )}
      {decides && sel && (panel === "move" || panel === "merge") && (
        <TargetPicker
          key={`${panel}-${keyOf(sel)}`}
          mode={panel}
          busy={busy}
          targets={conceptTargets(scheme.concepts ?? [], conceptOf(sel) ?? { tag: sel.tag, path: [] }, panel)}
          topLabel={t("knowledge.ontology.schemeTree.move.top")}
          onPick={(target, label) => void (panel === "move" ? move(sel, target, label) : merge(sel, target, label))}
          onCancel={() => setPanel(null)}
        />
      )}
      {decides && sel && panel === "split" && (
        <SplitPanel
          key={`split-${keyOf(sel)}`}
          scheme={scheme.name}
          node={sel}
          documents={selLevel?.documents ?? []}
          busy={busy}
          onSplit={(names, assigned) => void split(sel, names, assigned)}
          onCancel={() => setPanel(null)}
        />
      )}

      {sel && selLevel && <Documents node={sel} level={selLevel} />}
    </div>
  );
}

function NameForm({
  label,
  initial,
  submit,
  busy,
  onSubmit,
  onCancel,
}: {
  label: string;
  initial: string;
  submit: string;
  busy: boolean;
  onSubmit: (name: string) => void;
  onCancel: () => void;
}) {
  const t = useKnowledgeT();
  const [name, setName] = useState(initial);
  const trimmed = name.trim();
  return (
    <form
      className="onto-scheme-doc-form"
      onSubmit={(e) => {
        e.preventDefault();
        if (trimmed && trimmed !== initial) onSubmit(trimmed);
      }}
    >
      <label>
        <span>{label}</span>
        <input
          autoFocus
          value={name}
          onChange={(e) => setName(e.target.value)}
          onKeyDown={(e) => e.key === "Escape" && onCancel()}
        />
      </label>
      <div className="settings-row">
        <button type="submit" className="primary" disabled={busy || !trimmed || trimmed === initial}>
          {submit}
        </button>
        <button type="button" onClick={onCancel}>
          {t("knowledge.ontology.schemeTree.cancel")}
        </button>
      </div>
    </form>
  );
}

// TargetPicker is the keyboard path of a drag: the concepts a move or merge may target,
// and for a move the top of the scheme.
function TargetPicker({
  mode,
  busy,
  targets,
  topLabel,
  onPick,
  onCancel,
}: {
  mode: "move" | "merge";
  busy: boolean;
  targets: { chunk_id: string; label: string }[];
  topLabel: string;
  onPick: (target: string, label: string) => void;
  onCancel: () => void;
}) {
  const t = useKnowledgeT();
  const options = mode === "move" ? [{ chunk_id: TOP_TARGET, label: topLabel }, ...targets] : targets;
  const [value, setValue] = useState(options[0]?.chunk_id ?? "");
  const picked = options.find((o) => o.chunk_id === value);
  return (
    <form
      className="onto-scheme-doc-form"
      onSubmit={(e) => {
        e.preventDefault();
        if (picked) onPick(picked.chunk_id, picked.chunk_id === TOP_TARGET ? topLabel : picked.label);
      }}
    >
      {options.length === 0 ? (
        <p className="settings-help">{t("knowledge.ontology.schemeTree.merge.none")}</p>
      ) : (
        <label>
          <span>
            {mode === "move" ? t("knowledge.ontology.schemeTree.move.label") : t("knowledge.ontology.schemeTree.merge.label")}
          </span>
          <select autoFocus value={value} onChange={(e) => setValue(e.target.value)}>
            {options.map((o) => (
              <option key={o.chunk_id} value={o.chunk_id}>
                {o.label}
              </option>
            ))}
          </select>
        </label>
      )}
      <div className="settings-row">
        <button type="submit" className="primary" disabled={busy || !picked}>
          {mode === "move" ? t("knowledge.ontology.schemeTree.move.submit") : t("knowledge.ontology.schemeTree.merge.submit")}
        </button>
        <button type="button" onClick={onCancel}>
          {t("knowledge.ontology.schemeTree.cancel")}
        </button>
      </div>
    </form>
  );
}

// SplitPanel names the new concepts and says where each document of the split concept
// goes: by hand, or from node_stats split's recurring groups.
function SplitPanel({
  scheme,
  node,
  documents,
  busy,
  onSplit,
  onCancel,
}: {
  scheme: string;
  node: OntologySchemeTreeNode;
  documents: OntologySchemeTreeDocument[];
  busy: boolean;
  onSplit: (names: string[], assigned: Map<string, number>) => void;
  onCancel: () => void;
}) {
  const t = useKnowledgeT();
  const [names, setNames] = useState<string[]>(["", ""]);
  const [assigned, setAssigned] = useState<Map<string, number>>(() => new Map());
  const [docs, setDocs] = useState(documents);
  const [suggesting, setSuggesting] = useState(false);
  const [hint, setHint] = useState<string | null>(null);

  // The names kept are the non-empty ones; an assignment follows its name's position
  // among them.
  const kept = names.map((n, i) => ({ n: n.trim(), i })).filter((x) => x.n);
  const finalAssigned = new Map<string, number>();
  for (const [doc, i] of assigned) {
    const at = kept.findIndex((x) => x.i === i);
    if (at >= 0) finalAssigned.set(doc, at);
  }

  const suggest = async () => {
    setSuggesting(true);
    setHint(null);
    try {
      const res = await ontologySplitGroups(scheme);
      const groups = res.splits.find((s) => s.node_id === node.chunk_id)?.groups ?? [];
      if (groups.length === 0) {
        setHint(res.note ?? t("knowledge.ontology.schemeTree.split.noGroups"));
        return;
      }
      setNames(groups.map((g) => g.name));
      const next = new Map<string, number>();
      const known = new Map(docs.map((d) => [d.document_id, d]));
      const extra: OntologySchemeTreeDocument[] = [];
      groups.forEach((g, i) =>
        g.documents.forEach((d) => {
          next.set(d.document_id, i);
          if (!known.has(d.document_id)) {
            known.set(d.document_id, { document_id: d.document_id, title: d.title });
            extra.push({ document_id: d.document_id, title: d.title });
          }
        }),
      );
      setDocs((cur) => [...cur, ...extra]);
      setAssigned(next);
    } catch (e) {
      setHint(e instanceof Error ? e.message : String(e));
    } finally {
      setSuggesting(false);
    }
  };

  return (
    <form
      className="onto-scheme-doc-form onto-split"
      aria-label={t("knowledge.ontology.schemeTree.split.title", { name: node.name })}
      onSubmit={(e) => {
        e.preventDefault();
        if (kept.length > 0) onSplit(kept.map((x) => x.n), finalAssigned);
      }}
    >
      <div className="console-section-label">{t("knowledge.ontology.schemeTree.split.title", { name: node.name })}</div>
      <p className="settings-help">{t("knowledge.ontology.schemeTree.split.hint")}</p>
      {names.map((n, i) => (
        <label key={i}>
          <span>{t("knowledge.ontology.schemeTree.split.nameLabel", { n: i + 1 })}</span>
          <input value={n} onChange={(e) => setNames((cur) => cur.map((x, j) => (j === i ? e.target.value : x)))} />
        </label>
      ))}
      <div className="settings-row">
        <button type="button" onClick={() => setNames((cur) => [...cur, ""])}>
          {t("knowledge.ontology.schemeTree.split.addName")}
        </button>
        <button type="button" disabled={suggesting} onClick={() => void suggest()}>
          {suggesting ? t("knowledge.ontology.schemeTree.split.suggesting") : t("knowledge.ontology.schemeTree.split.suggest")}
        </button>
      </div>
      {hint && <p className="settings-help">{hint}</p>}
      {docs.length > 0 && (
        <ul className="onto-split-docs">
          {docs.map((d) => (
            <li key={d.document_id}>
              <label>
                <span>{d.title || d.document_id}</span>
                <select
                  aria-label={t("knowledge.ontology.schemeTree.split.goesTo", { title: d.title || d.document_id })}
                  value={String(assigned.get(d.document_id) ?? -1)}
                  onChange={(e) =>
                    setAssigned((cur) => {
                      const next = new Map(cur);
                      const v = Number(e.target.value);
                      if (v < 0) next.delete(d.document_id);
                      else next.set(d.document_id, v);
                      return next;
                    })
                  }
                >
                  <option value="-1">{t("knowledge.ontology.schemeTree.split.stays")}</option>
                  {names.map((n, i) =>
                    n.trim() ? (
                      <option key={i} value={String(i)}>
                        {n.trim()}
                      </option>
                    ) : null,
                  )}
                </select>
              </label>
            </li>
          ))}
        </ul>
      )}
      <div className="settings-row">
        <button type="submit" className="primary" disabled={busy || kept.length === 0}>
          {t("knowledge.ontology.schemeTree.split.submit")}
        </button>
        <button type="button" onClick={onCancel}>
          {t("knowledge.ontology.schemeTree.cancel")}
        </button>
      </div>
    </form>
  );
}

// Documents lists the documents placed on the selected node itself (one page).
function Documents({ node, level }: { node: OntologySchemeTreeNode; level: Level }) {
  const t = useKnowledgeT();
  return (
    <div className="onto-tree-docs">
      <div className="console-section-label">{t("knowledge.ontology.schemeTree.documents.title")}</div>
      {level.documents.length === 0 ? (
        <p className="settings-help">{t("knowledge.ontology.schemeTree.documents.none")}</p>
      ) : (
        <>
          <ul>
            {level.documents.map((d) => (
              <li key={d.document_id} title={d.path ?? d.document_id}>
                {d.title || d.document_id}
                {d.placement?.status === "proposed" && (
                  <span className="console-mark">{t("knowledge.ontology.schemeTree.documents.proposed")}</span>
                )}
              </li>
            ))}
          </ul>
          {node.direct_members > level.documents.length && (
            <p className="settings-help">
              {t("knowledge.ontology.schemeTree.documents.shown", { shown: level.documents.length, total: node.direct_members })}
            </p>
          )}
        </>
      )}
    </div>
  );
}
