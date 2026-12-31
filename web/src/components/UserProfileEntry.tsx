import { useState } from "react";
import { createPortal } from "react-dom";
import { useNavigate } from "react-router-dom";
import { createUserProfile, loadUserProfile, type BrowseScope } from "../api";
import ErrorNotice from "./ErrorNotice";
import { useKnowledgeT } from "../i18n/knowledge";

// UserProfileEntry is the Documents page's way to a user's profile, which is not in
// the tree until its owner saves one (creating it gives the user a scope of their
// own, so the server does not do that at sign-up). A saved profile opens as the
// document it is; before that, the template is edited here as one text and the
// first save creates the document.
export default function UserProfileEntry({ browse }: { browse?: BrowseScope }) {
  const t = useKnowledgeT();
  const navigate = useNavigate();
  // The text being edited; null when the editor is closed.
  const [draft, setDraft] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [savedElsewhere, setSavedElsewhere] = useState("");
  const [error, setError] = useState<unknown>(null);

  const show = (documentId: string) => navigate(`/documents/${encodeURIComponent(documentId)}?scope=user`);

  const run = async (work: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await work();
    } catch (e) {
      setError(e);
    } finally {
      setBusy(false);
    }
  };

  const open = () =>
    run(async () => {
      const p = await loadUserProfile(browse);
      if (p.document_id) show(p.document_id);
      else setDraft(p.markdown);
    });

  const save = () =>
    run(async () => {
      // Another tab, or the user's own agent, may have saved one since: creating a
      // second would take the path from it.
      const now = await loadUserProfile(browse);
      if (now.document_id) {
        setSavedElsewhere(now.document_id);
        return;
      }
      show((await createUserProfile(draft ?? "", browse)).document_id);
    });

  const close = () => {
    setDraft(null);
    setSavedElsewhere("");
    setError(null);
  };

  return (
    <>
      <button type="button" onClick={open} disabled={busy}>
        {t("knowledge.profile.open")}
      </button>
      {draft === null && <ErrorNotice error={error} />}
      {draft !== null &&
        createPortal(
          <div className="modal-overlay">
            <div className="modal library-modal user-profile-editor" role="dialog" aria-label={t("knowledge.profile.open")}>
              <h3>{t("knowledge.profile.open")}</h3>
              <p className="settings-muted">{t("knowledge.profile.help")}</p>
              <textarea
                value={draft}
                onChange={(e) => setDraft(e.target.value)}
                aria-label={t("knowledge.profile.text")}
                rows={24}
                spellCheck
              />
              {savedElsewhere !== "" && (
                <div className="error-banner" role="alert">
                  {t("knowledge.profile.savedElsewhere")}{" "}
                  <button type="button" onClick={() => show(savedElsewhere)}>
                    {t("knowledge.profile.openSaved")}
                  </button>
                </div>
              )}
              <ErrorNotice error={error} />
              <div className="modal-buttons">
                <button type="button" onClick={close} disabled={busy}>
                  {t("knowledge.profile.cancel")}
                </button>
                <button type="button" className="primary" onClick={save} disabled={busy || draft.trim() === "" || savedElsewhere !== ""}>
                  {busy ? t("knowledge.profile.saving") : t("knowledge.profile.save")}
                </button>
              </div>
            </div>
          </div>,
          document.body,
        )}
    </>
  );
}
