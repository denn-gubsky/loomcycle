// codeLock is FoldedFieldList's codeReadOnly, passed as a spread: the Library
// also runs beside a @loomcycle/def-fields older than the prop, which leaves
// the field editable and the refusal to the server.
export function codeLock(codeReadOnly: boolean | undefined): { codeReadOnly?: boolean } {
  return codeReadOnly ? { codeReadOnly } : {};
}
