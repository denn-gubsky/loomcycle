import { useRef, useState, type FormEvent } from "react";
import type {
  BoardScope,
  GroupAxis,
  LayoutKind,
  SavedView,
  SortField,
  ViewLayout,
  ViewQuery,
} from "../types";
import { useLoomboardData } from "../lib/dataLayer";
import { useLbT } from "../i18n/text";

// ViewEditor creates or edits a saved view — the query builder (the RFC BS axes:
// source / type / status / tag / under_path) + the layout picker. On save it
// persists a `type=view` Document (create) or patches its fields (edit).
export default function ViewEditor({
  scope,
  existing,
  onSaved,
  onCancel,
  onError,
}: {
  scope: BoardScope;
  existing?: SavedView;
  onSaved: () => void;
  onCancel: () => void;
  onError?: (e: unknown) => void;
}) {
  const data = useLoomboardData();
  const t = useLbT();
  const q0 = existing?.query;
  const l0 = existing?.layout;

  const [title, setTitle] = useState(existing?.title ?? "");
  const [source, setSource] = useState<"documents" | "chunks">(q0?.source ?? "documents");
  const [type, setType] = useState(q0?.type ?? "");
  const [status, setStatus] = useState(q0?.status ?? "");
  const [tag, setTag] = useState(q0?.tag ?? "");
  const [underPath, setUnderPath] = useState(q0?.underPath ?? "");
  const [documentId, setDocumentId] = useState(q0?.documentId ?? "");
  const [kind, setKind] = useState<LayoutKind>(l0?.kind ?? "table");
  const [groupBy, setGroupBy] = useState<GroupAxis>(l0?.groupBy ?? "status");
  const [sortBy, setSortBy] = useState<SortField>(l0?.sortBy ?? "updated");

  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const onErrorRef = useRef(onError);
  onErrorRef.current = onError;

  function buildQuery(): ViewQuery {
    const query: ViewQuery = { source };
    if (source === "chunks" && documentId.trim()) query.documentId = documentId.trim();
    if (underPath.trim()) query.underPath = underPath.trim();
    if (type.trim()) query.type = type.trim();
    if (status.trim()) query.status = status.trim();
    if (tag.trim()) query.tag = tag.trim();
    return query;
  }

  function buildLayout(): ViewLayout {
    return { kind, groupBy, sortBy, sortDir: "desc" };
  }

  async function onSubmit(e: FormEvent) {
    e.preventDefault();
    if (busy) return;
    if (!title.trim()) {
      setErr(t("editor.needsTitle"));
      return;
    }
    setBusy(true);
    setErr(null);
    try {
      if (existing) {
        await data.updateView(scope, existing.rootChunkId, existing.revision ?? 1, {
          query: buildQuery(),
          layout: buildLayout(),
        });
      } else {
        await data.saveView(scope, { title: title.trim(), query: buildQuery(), layout: buildLayout() });
      }
      onSaved();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
      onErrorRef.current?.(e2);
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="view-editor" onSubmit={onSubmit}>
      <div className="view-editor-head">{existing ? t("editor.editHead") : t("editor.newHead")}</div>

      <label className="field">
        <span>{t("editor.title")}</span>
        <input value={title} onChange={(e) => setTitle(e.target.value)} placeholder={t("editor.titlePlaceholder")} />
      </label>

      <div className="field-row">
        <label className="field">
          <span>{t("editor.source")}</span>
          <select value={source} onChange={(e) => setSource(e.target.value as "documents" | "chunks")}>
            <option value="documents">{t("editor.sourceDocuments")}</option>
            <option value="chunks">{t("editor.sourceChunks")}</option>
          </select>
        </label>
        <label className="field">
          <span>{t("editor.layout")}</span>
          <select value={kind} onChange={(e) => setKind(e.target.value as LayoutKind)}>
            <option value="table">{t("editor.layoutTable")}</option>
            <option value="cards">{t("editor.layoutCards")}</option>
            <option value="kanban">{t("editor.layoutKanban")}</option>
            <option value="list">{t("editor.layoutList")}</option>
          </select>
        </label>
      </div>

      <div className="field-row">
        <label className="field">
          <span>{t("editor.type")}</span>
          <input value={type} onChange={(e) => setType(e.target.value)} placeholder={t("editor.typePlaceholder")} />
        </label>
        <label className="field">
          <span>{t("editor.status")}</span>
          <input value={status} onChange={(e) => setStatus(e.target.value)} placeholder={t("editor.statusPlaceholder")} />
        </label>
      </div>

      <div className="field-row">
        <label className="field">
          <span>{t("editor.tag")}</span>
          <input value={tag} onChange={(e) => setTag(e.target.value)} placeholder={t("editor.tagPlaceholder")} />
        </label>
        <label className="field">
          <span>{t("editor.underPath")}</span>
          <input value={underPath} onChange={(e) => setUnderPath(e.target.value)} placeholder="/loomcycle/rfcs" />
        </label>
      </div>

      {source === "chunks" && (
        <label className="field">
          <span>{t("editor.documentId")}</span>
          <input value={documentId} onChange={(e) => setDocumentId(e.target.value)} placeholder="document_id" />
        </label>
      )}

      {kind === "kanban" && (
        <label className="field">
          <span>{t("editor.groupBy")}</span>
          <select value={groupBy} onChange={(e) => setGroupBy(e.target.value as GroupAxis)}>
            <option value="status">{t("editor.groupStatus")}</option>
            <option value="type">{t("editor.groupType")}</option>
          </select>
        </label>
      )}

      <label className="field">
        <span>{t("editor.sortBy")}</span>
        <select value={sortBy} onChange={(e) => setSortBy(e.target.value as SortField)}>
          <option value="updated">{t("editor.sortUpdated")}</option>
          <option value="title">{t("editor.sortTitle")}</option>
          <option value="position">{t("editor.sortPosition")}</option>
        </select>
      </label>

      {err && <div className="view-editor-error">{err}</div>}

      <div className="view-editor-actions">
        <button type="button" className="btn-ghost" onClick={onCancel} disabled={busy}>
          {t("editor.cancel")}
        </button>
        <button type="submit" className="btn-primary" disabled={busy}>
          {busy ? t("editor.saving") : existing ? t("editor.save") : t("editor.create")}
        </button>
      </div>
    </form>
  );
}
