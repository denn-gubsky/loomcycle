import { useState } from "react";
import { LocaleScope } from "@loomcycle/i18n";
import UniverseNavigator, { type UniverseNavigatorProps } from "./UniverseNavigator";
import type { UniverseSelection } from "../types";

// UniverseView is the standalone root: the navigator with its own selection
// state and theme, for a host that shows the map on its own page (loomboard's
// gated view, a full-screen route). Styles ship separately:
// `import "@loomcycle/universe/styles.css"`.
export interface UniverseViewProps extends Omit<UniverseNavigatorProps, "selection"> {
  theme?: "light" | "dark";
  /** Initial selection; afterwards the view owns it. */
  defaultSelection?: UniverseSelection;
}

export default function UniverseView({
  theme,
  defaultSelection,
  onSelect,
  locale,
  catalogs,
  overrides,
  ...rest
}: UniverseViewProps) {
  const [selection, setSelection] = useState<UniverseSelection | undefined>(defaultSelection);
  // The locale props scope the whole root; the navigator inside inherits them.
  // `lang` is set only when a locale was given.
  return (
    <LocaleScope locale={locale} catalogs={catalogs} overrides={overrides}>
      <div
        className="loomcycle-universe-root"
        {...(theme ? { "data-theme": theme } : {})}
        {...(locale ? { lang: locale } : {})}
      >
        <UniverseNavigator
          {...rest}
          selection={selection}
          onSelect={(sel) => {
            setSelection(sel);
            onSelect?.(sel);
          }}
        />
      </div>
    </LocaleScope>
  );
}
