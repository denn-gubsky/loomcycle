// What the credential forms share: reading the allowed-URLs field, and
// telling a disabled credential store from any other refusal.

// isCredStoreDisabled detects the fail-closed error surfaced when the operator
// hasn't set LOOMCYCLE_SECRET_KEY (the inline backend is off). The server returns
// the tool's error text verbatim inside the 422 envelope, so we match its markers.
export function isCredStoreDisabled(msg: string): boolean {
  return (
    msg.includes("LOOMCYCLE_SECRET_KEY") ||
    msg.includes("no credential engine") ||
    msg.includes("disabled")
  );
}

// parseAllowedURLs turns the form's text into the request field. Empty text
// sends no field at all, which the server reads as "no restriction" for a new
// secret, "the resource" for a new OAuth credential and "keep what it has" for
// an existing one. "none" sends an empty list: the value is sent nowhere.
export function parseAllowedURLs(text: string): { allowed_urls?: string[] } {
  const t = text.trim();
  if (!t) return {};
  if (t.toLowerCase() === "none") return { allowed_urls: [] };
  return { allowed_urls: t.split(/[\s,]+/).filter(Boolean) };
}
