// Paging a cut scheme on the Ontology page (RFC GM P1.5, PR6 UI). GET /v1/_ontology
// carries a scheme's first 500 concepts, with concepts_total and concepts_next when it
// has more; GET /v1/_ontology/schemes/concepts reads on from concepts_next. Pure apart
// from the fetch it is handed, so it is tested without rendering.

import type { OntologyScheme, OntologySchemeConceptsPage } from "../api";
import { ApiError } from "./apiError";

export type FetchSchemePage = (scheme: string, after?: string) => Promise<OntologySchemeConceptsPage>;

export interface SchemeLoadResult {
  scheme: OntologyScheme;
  /** The content version the scheme's concepts were read under now; undefined when
   *  no read said (a partial read leaves it out), so the next page compares nothing. */
  version?: string;
  /** True when the scheme was read again from its first concept: the cursor no longer
   *  named a concept (409 cursor_stale), or the ontology changed between pages. */
  reloaded: boolean;
}

// withPage puts a page's concepts on the scheme: appended after the ones it holds, or
// in their place on a read from the top.
function withPage(s: OntologyScheme, page: OntologySchemeConceptsPage, append: boolean): OntologyScheme {
  const concepts = append ? [...(s.concepts ?? []), ...page.concepts] : page.concepts;
  return { ...s, concepts, concepts_total: page.total, concepts_next: page.next };
}

// loadMoreSchemeConcepts reads the page after the scheme's concepts_next and appends
// it. knownVersion is the content version the concepts it holds were read under (the
// ontology read's, then each page's). A 409 cursor_stale, or a page whose content
// version differs from knownVersion (compared only when both are present), means the
// concepts held may no longer be the scheme's: the scheme is read again from the top
// rather than mixing two editions of it. Any other refusal is thrown.
export async function loadMoreSchemeConcepts(
  scheme: OntologyScheme,
  knownVersion: string | undefined,
  fetchPage: FetchSchemePage,
): Promise<SchemeLoadResult> {
  if (!scheme.concepts_next) return { scheme, version: knownVersion, reloaded: false };
  let page: OntologySchemeConceptsPage | null = null;
  try {
    page = await fetchPage(scheme.name, scheme.concepts_next);
  } catch (e) {
    if (!(e instanceof ApiError && (e.code === "cursor_stale" || e.status === 409))) throw e;
  }
  if (page && !(knownVersion && page.content_version && page.content_version !== knownVersion)) {
    return { scheme: withPage(scheme, page, true), version: page.content_version ?? knownVersion, reloaded: false };
  }
  const first = await fetchPage(scheme.name);
  return { scheme: withPage(scheme, first, false), version: first.content_version, reloaded: true };
}
