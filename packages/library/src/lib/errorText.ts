import { createElement, type ReactNode } from "react";
import { LoomcycleI18nProvider, type ErrorFormatter } from "@loomcycle/i18n";

// ErrorFormatter is the host's wording for an error it recognizes, or
// undefined to keep the Library's own. The Library cannot parse every refusal
// the runtime writes (an access-control denial names the action, the resource
// and the rule that decided), and a host that already does — the loomcycle Web
// UI — should not have its pages and the Library read differently. A host
// without one passes nothing and gets the error's message, as before.
//
// Since RFC HQ the type is the i18n core's, which also hands the formatter the
// active locale; a formatter written for the one-argument form still fits it.
// The formatter travels in the core's context, so one set on a host's
// LoomcycleI18nProvider reaches the Library as well as <Library formatError>.
export type { ErrorFormatter };
export { useErrorText } from "@loomcycle/i18n";

export function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// describeError is the text an error renders as: the host's wording when it
// has one, else `fallback` (the error's message, or a site's own explanation).
export function describeError(
  e: unknown,
  format: ErrorFormatter | undefined,
  fallback: (e: unknown) => string = errorMessage,
  locale = "en",
): string {
  return format?.(e, { locale }) ?? fallback(e);
}

/** Sets the formatter for the components below; unset inherits the host's. */
export function ErrorFormatterProvider({ value, children }: { value?: ErrorFormatter; children?: ReactNode }) {
  return createElement(LoomcycleI18nProvider, { formatError: value }, children);
}
