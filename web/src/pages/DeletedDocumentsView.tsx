import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useFocusTenant, useUserId } from "../components/Layout";
import {
  documentListDeleted,
  documentRestore,
  type DeletedEntry,
  type DeletedListing,
  type DocScope,
} from "../api";
import { humanBytes } from "../lib/fileCaptured";
import { useKnowledgeT } from "../i18n/knowledge";

// DeletedDocumentsView is the "Recently deleted" page (RFC HW P4a): what a
// scope's deletes still keep, until the operator's window ends. Each row shows
// when it goes for good and the space it holds against the scope's quota (Q8),
// and restores it. The server decides who may: the scope's owner, the tenant's
// operator and the admin, with the access-control delete permission. A list the
// caller may not read in full is refused whole, so a refusal is shown as is.
// The browse subject and tenant are the topbar's, as on the Documents page.

const NS_PER_DAY = 86_400_000_000_000;

export default function DeletedDocumentsView() {
  const t = useKnowledgeT();
  const userId = useUserId();
  const focusTenant = useFocusTenant();
  const [scope, setScope] = useState<DocScope>("user");
  const [listing, setListing] = useState<DeletedListing | null>(null);
  const [err, setErr] = useState("");
  const [busy, setBusy] = useState("");
  const [renaming, setRenaming] = useState<{ id: string; path: string } | null>(
    null,
  );
  const browse = {
    scopeId: userId || undefined,
    tenant: focusTenant || undefined,
  };

  const load = useCallback(async () => {
    try {
      setListing(
        await documentListDeleted(scope, {
          scopeId: userId || undefined,
          tenant: focusTenant || undefined,
        }),
      );
    } catch (e) {
      setListing(null);
      setErr(e instanceof Error ? e.message : String(e));
    }
  }, [scope, userId, focusTenant]);

  useEffect(() => {
    setErr("");
    void load();
  }, [load]);

  const restore = async (e: DeletedEntry, path?: string) => {
    const key = e.chunk_id ?? e.document_id;
    setBusy(key);
    setErr("");
    try {
      await documentRestore(
        e.chunk_id
          ? { chunk_id: e.chunk_id }
          : { id: e.document_id, ...(path ? { path } : {}) },
        scope,
        browse,
      );
      setRenaming(null);
      await load();
    } catch (x) {
      setErr(x instanceof Error ? x.message : String(x));
    } finally {
      setBusy("");
    }
  };

  const nowNs = Date.now() * 1_000_000;
  const daysLeft = (e: DeletedEntry) =>
    Math.max(0, Math.floor((e.restorable_until - nowNs) / NS_PER_DAY));
  const rows = listing ? [...listing.documents, ...listing.chunks] : [];

  return (
    <div className="console-page deleted-page">
      <div className="console-title">
        <h2>{t("knowledge.deleted.title")}</h2>
        <Link to="/documents">{t("knowledge.deleted.back")}</Link>
      </div>
      <p className="muted">
        {listing
          ? t("knowledge.deleted.help", {
              days: listing.retention_days,
              held: humanBytes(listing.held_bytes),
            })
          : t("knowledge.deleted.helpLoading")}
      </p>
      <label>
        {t("knowledge.deleted.scope")}{" "}
        <select
          value={scope}
          onChange={(ev) => setScope(ev.target.value as DocScope)}
        >
          <option value="user">{t("knowledge.deleted.scopeUser")}</option>
          <option value="tenant">{t("knowledge.deleted.scopeTenant")}</option>
        </select>
      </label>
      {err && <div className="settings-error">{err}</div>}
      {listing && rows.length === 0 && (
        <div className="empty">{t("knowledge.deleted.empty")}</div>
      )}
      {rows.length > 0 && (
        <table className="settings-table deleted-table">
          <thead>
            <tr>
              <th>{t("knowledge.deleted.colWhat")}</th>
              <th>{t("knowledge.deleted.colDeleted")}</th>
              <th>{t("knowledge.deleted.colLeft")}</th>
              <th>{t("knowledge.deleted.colHeld")}</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows.map((e) => {
              const key = e.chunk_id ?? e.document_id;
              return (
                <tr key={key}>
                  <td>
                    <div>{e.title || key}</div>
                    <div className="muted">
                      {e.chunk_id
                        ? t("knowledge.deleted.chunkOf", {
                            document: e.document_id,
                          })
                        : (e.paths ?? []).join(", ")}
                    </div>
                  </td>
                  <td>
                    {new Date(e.deleted_at / 1_000_000).toLocaleString()}
                    {e.deleted_by && (
                      <div className="muted">{e.deleted_by}</div>
                    )}
                  </td>
                  <td>
                    {t("knowledge.deleted.daysLeft", { count: daysLeft(e) })}
                  </td>
                  <td>
                    {humanBytes(e.held_bytes)}
                    <div className="muted">
                      {t("knowledge.deleted.chunks", { count: e.chunk_count })}
                    </div>
                  </td>
                  <td>
                    {renaming?.id === key ? (
                      <form
                        onSubmit={(ev) => {
                          ev.preventDefault();
                          void restore(e, renaming.path);
                        }}
                      >
                        <input
                          value={renaming.path}
                          placeholder={t(
                            "knowledge.deleted.newPathPlaceholder",
                          )}
                          onChange={(ev) =>
                            setRenaming({ id: key, path: ev.target.value })
                          }
                        />
                        <button
                          type="submit"
                          disabled={busy === key || !renaming.path}
                        >
                          {t("knowledge.deleted.restoreAs")}
                        </button>
                      </form>
                    ) : (
                      <>
                        <button
                          type="button"
                          disabled={busy === key}
                          onClick={() => void restore(e)}
                        >
                          {t("knowledge.deleted.restore")}
                        </button>
                        {!e.chunk_id && (
                          <button
                            type="button"
                            className="link"
                            onClick={() => setRenaming({ id: key, path: "" })}
                          >
                            {t("knowledge.deleted.underNewPath")}
                          </button>
                        )}
                      </>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      {listing?.truncated && (
        <p className="muted">{t("knowledge.deleted.truncated")}</p>
      )}
    </div>
  );
}
