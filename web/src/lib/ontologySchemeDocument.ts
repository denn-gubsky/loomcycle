import type {
  CreateOntologySchemeDocumentRefusal,
  CreateOntologySchemeDocumentResult,
  OntologyScheme,
} from "../api";
import type { KnowledgeT } from "../i18n/knowledge";
import { englishKnowledgeT } from "./ontologyText";

// Giving an empty scheme a scheme document of its own from the Ontology page (RFC GM
// P1.5, POST /v1/_ontology/schemes/document). The route has no plan step of its own: it
// answers plan_required / plan_stale with the current fingerprint when the entry write
// needs one, so the page asks the operator again, saying the ontology changed, and sends
// that fingerprint only on a second yes. Pure, so the wording is tested without the page.

// schemeIsEmpty is the state the route accepts: no @document and no concept read. A
// pending proposal under the entry is not in the read; the server refuses that case
// (scheme_not_empty) and the page shows its sentence.
export function schemeIsEmpty(s: OntologyScheme): boolean {
  return !s.document && (s.concepts ?? []).length === 0 && !s.concepts_total;
}

// defaultSchemeDocTitle and defaultSchemeDocPath are the server's defaults, shown as the
// fields' placeholders. The path mirrors the runtime's slug ([a-z0-9._-], others "-",
// trimmed of "-"); "" when the name makes none, and then the operator must give a path.
// The server bases the path on the ontology document's Path name; the page knows the
// one the read reports, which is that name unless the operator renamed the document.
export function defaultSchemeDocTitle(scheme: string): string {
  return `${scheme} concepts`;
}

export function defaultSchemeDocPath(ontologyPath: string | undefined, scheme: string): string {
  const slug = Array.from(scheme.toLowerCase())
    .map((r) => (/[a-z0-9._-]/.test(r) ? r : "-"))
    .join("")
    .replace(/^-+|-+$/g, "");
  if (!slug || !ontologyPath) return "";
  return `${ontologyPath.replace(/\/+$/, "")}-schemes/${slug}`;
}

export interface SchemeDocumentSteps {
  create: (fingerprint?: string) => Promise<
    { ok: true; data: CreateOntologySchemeDocumentResult } | { ok: false; refusal: CreateOntologySchemeDocumentRefusal }
  >;
  confirm: (text: string) => boolean;
}

// createSchemeDocumentConfirmed asks, creates, and on a plan refusal asks once more
// (naming the server's reason) before sending its fingerprint. It returns null when the
// operator declines either question. Any other refusal, or a second plan refusal, is
// thrown as "not created: <the server's sentence>".
export async function createSchemeDocumentConfirmed(
  name: string,
  shown: { title: string; path: string },
  steps: SchemeDocumentSteps,
  tr: KnowledgeT = englishKnowledgeT,
): Promise<CreateOntologySchemeDocumentResult | null> {
  if (!steps.confirm(schemeDocumentConfirmText(name, shown, tr))) return null;
  let fingerprint: string | undefined;
  for (let attempt = 0; ; attempt++) {
    const r = await steps.create(fingerprint);
    if (r.ok) return r.data;
    const { code, error, fingerprint: fp } = r.refusal;
    const reason = error || code || String(r.refusal.status);
    if (attempt === 0 && (code === "plan_required" || code === "plan_stale") && fp) {
      if (!steps.confirm(tr("knowledge.ontology.scheme.document.confirmAgain", { name, reason }))) return null;
      fingerprint = fp;
      continue;
    }
    throw new Error(tr("knowledge.ontology.scheme.document.refused", { reason }));
  }
}

// schemeDocumentConfirmText is the first question: what is made, and where. An empty
// field reads as the server's default.
export function schemeDocumentConfirmText(
  name: string,
  shown: { title: string; path: string },
  tr: KnowledgeT = englishKnowledgeT,
): string {
  return tr("knowledge.ontology.scheme.document.confirm", {
    name,
    title: shown.title,
    path: shown.path || tr("knowledge.ontology.scheme.document.serverPath"),
  });
}

// schemeDocumentResultText is the short account shown on the scheme after the create.
export function schemeDocumentResultText(res: CreateOntologySchemeDocumentResult, tr: KnowledgeT = englishKnowledgeT): string {
  return tr("knowledge.ontology.scheme.document.done", { document: res.document_id, path: res.path });
}
