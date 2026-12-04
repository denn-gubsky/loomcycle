import { Languages } from "lucide-react";
import { useWebT } from "../i18n";
import { useLanguage } from "../i18n/I18nRoot";
import { LANGUAGES, isLanguage } from "../i18n/language";

// LanguageMenu picks the Web UI's language (RFC HQ P7). A native select: it is
// keyboard- and screen-reader-ready as it stands, and three rows need no more.
// Each language is named in its own language, so a reader who cannot read the
// current one still finds theirs. Marked beta until every page is translated.
export default function LanguageMenu({ id = "ui_language" }: { id?: string }) {
  const t = useWebT();
  const { language, setLanguage } = useLanguage();
  return (
    <span className="language-menu" title={t("shell.language.beta")}>
      <label htmlFor={id} className="language-menu-icon">
        <Languages size={16} aria-hidden="true" />
      </label>
      <select
        id={id}
        aria-label={t("shell.language.label")}
        value={language}
        onChange={(e) => {
          if (isLanguage(e.target.value)) setLanguage(e.target.value);
        }}
      >
        {LANGUAGES.map((l) => (
          <option key={l.code} value={l.code} lang={l.code}>
            {l.name}
          </option>
        ))}
      </select>
      <sup className="language-menu-beta">{t("shell.language.betaMark")}</sup>
    </span>
  );
}
